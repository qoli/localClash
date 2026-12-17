package poolprepare

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"time"

	"localclash/internal/poolcontract"
	"localclash/internal/smartexternal"
)

// A sample is an opt-in read of the existing controller. Preserve lexical
// order and alias classes, never subscription definitions or credentials.
// A name hash only joins a log line to this inventory. History follows ID.
type AutomaticSample struct {
	SchemaVersion int            `json:"schema_version"`
	Revision      string         `json:"revision"`
	ProviderAt    time.Time      `json:"provider_at"`
	HealthAt      time.Time      `json:"health_at"`
	CapturedAt    time.Time      `json:"captured_at"`
	WeightsLoaded bool           `json:"weights_loaded"`
	Members       []string       `json:"members"`
	Proxies       []sampledProxy `json:"proxies"`
}

type sampledProxy struct {
	Key   string `json:"key"`
	Alias int    `json:"alias"`
	automaticSignal
}

func AutomaticNameKey(name string) string {
	h := sha256.Sum256([]byte(name))
	return hex.EncodeToString(h[:])
}

func SampleAutomatic(ctx context.Context, input poolcontract.Input, reader JSONReader) (AutomaticSample, error) {
	var sample AutomaticSample
	snapshot, err := readAutomaticSnapshot(ctx, input, reader, time.Time{})
	if err != nil {
		return sample, err
	}
	var provider struct {
		UpdatedAt time.Time `json:"updatedAt"`
		Proxies   []struct {
			Name string `json:"name"`
		} `json:"proxies"`
	}
	if err := reader.ReadJSON(ctx, "/providers/proxies/"+poolcontract.Automatic().Provider, &provider); err != nil {
		return sample, err
	}
	sample = AutomaticSample{
		SchemaVersion: 1, Revision: input.Revision, ProviderAt: provider.UpdatedAt,
		HealthAt: snapshot.at.UTC(), CapturedAt: time.Now().UTC(), WeightsLoaded: snapshot.source.weightsRead,
	}
	var names []string
	for name := range snapshot.source.byName {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		sample.Proxies = append(sample.Proxies, sampledProxy{Key: AutomaticNameKey(name), Alias: snapshot.source.byName[name], automaticSignal: snapshot.signal(name)})
	}
	for _, p := range provider.Proxies {
		sample.Members = append(sample.Members, AutomaticNameKey(p.Name))
	}
	if err := sample.Validate(); err != nil {
		return AutomaticSample{}, err
	}
	return sample, nil
}

func (s AutomaticSample) Validate() error {
	if s.SchemaVersion != 1 || s.Revision == "" || s.ProviderAt.IsZero() || s.HealthAt.IsZero() || s.CapturedAt.Before(s.HealthAt) || s.CapturedAt.Before(s.ProviderAt) || len(s.Proxies) == 0 || len(s.Members) == 0 || len(s.Members) > poolcontract.AutomaticLimit {
		return errors.New("incomplete automatic sample")
	}
	ids := make(map[string]string, len(s.Proxies))
	for _, p := range s.Proxies {
		if !smartexternal.ValidEndpointID(p.Key) || p.Alias < 0 || p.Alias >= len(s.Proxies) || (p.Endpoint != "" && !smartexternal.ValidEndpointID(p.Endpoint)) {
			return errors.New("invalid automatic sample key, alias or endpoint")
		}
		if _, ok := ids[p.Key]; ok {
			return errors.New("duplicate proxy key in sample")
		}
		ids[p.Key] = p.Endpoint
	}
	seen := map[string]bool{}
	for _, name := range s.Members {
		id := ids[name]
		if id == "" || seen[id] {
			return errors.New("missing or duplicate provider endpoint in sample")
		}
		seen[id] = true
	}
	return nil
}

// If a later health probe is already in the sample, use the latest probe
// known by the cutoff. Without a later probe the controller's alive bit is
// authoritative. recentAvailability still applies all freshness gates.
func (p sampledProxy) signalAt(cut time.Time) automaticSignal {
	signal := p.automaticSignal
	var latest DelayObservation
	later := false
	for _, h := range p.Health.History {
		if h.Time.After(cut) {
			later = true
			continue
		}
		if !h.Time.Before(latest.Time) {
			latest = h
		}
	}
	if later {
		signal.Health.Alive = latest.Delay > 0
	}
	return signal
}

type AutomaticScenario struct {
	Limit, HistorySlots          int
	Eligible, Unmeasured, Proven int
	Reserved                     int
	Promoted                     map[string]bool
	Endpoints                    map[string]bool
}

// CompareAutomatic uses the same prior membership for every alternative.
// Changing the prior would mix the capacity effect with a different history.
func (s AutomaticSample) CompareAutomatic(previous []string, lag time.Duration) ([]AutomaticScenario, error) {
	if err := s.Validate(); err != nil {
		return nil, err
	}
	if lag < 0 || lag > 5*time.Second {
		return nil, errors.New("automatic health lag must be between 0s and 5s")
	}
	cut := s.ProviderAt.Add(-lag)
	old := map[string]bool{}
	for _, key := range previous {
		old[key] = true
	}
	var incumbents []string
	signals := make(map[string]automaticSignal, len(s.Proxies))
	var candidates []Candidate
	groups := map[int]int{}
	for i, p := range s.Proxies {
		// Fixed width preserves original name ordering without retaining names.
		name := fmt.Sprintf("%010d", i)
		signals[name] = p.signalAt(cut)
		if old[p.Key] {
			incumbents = append(incumbents, name)
		}
		j, ok := groups[p.Alias]
		if !ok {
			j = len(candidates)
			groups[p.Alias] = j
			candidates = append(candidates, Candidate{})
		}
		candidates[j].Names = append(candidates[j].Names, name)
	}
	ranked, err := rankAutomatic(candidates, incumbents, cut, func(name string) automaticSignal { return signals[name] })
	if err != nil {
		return nil, err
	}
	byName := make(map[string]availability, len(ranked))
	for _, a := range ranked {
		byName[a.name] = a
	}
	// Ask the same selector for the unbounded, deduplicated availability
	// order. Every cap uses that same order before history and exploration.
	ordinary := selectWithHistory(slices.Clone(ranked), len(ranked), 0)
	position := make(map[string]int, len(ordinary.Names))
	for i, name := range ordinary.Names {
		position[name] = i + 1
	}
	var out []AutomaticScenario
	for _, policy := range []struct{ limit, slots int }{
		{poolcontract.AutomaticLimit, automaticHistorySlots},
		{160, automaticHistorySlots}, {160, 16}, {160, 24},
		{128, automaticHistorySlots}, {128, 16},
	} {
		limit, slots := policy.limit, policy.slots
		var selected AutomaticSelection
		if slots == automaticHistorySlots {
			selected = automaticMembership(slices.Clone(ranked), limit)
		} else {
			selected = selectWithHistory(slices.Clone(ranked), limit, slots)
		}
		scenario := AutomaticScenario{
			Limit: limit, HistorySlots: slots, Eligible: selected.Eligible,
			Endpoints: map[string]bool{}, Promoted: map[string]bool{},
		}
		for _, name := range selected.Names {
			a := byName[name]
			if a.endpoint == "" {
				return nil, errors.New("selected proxy lacks stable endpoint for replay")
			}
			scenario.Endpoints[a.endpoint] = true
			if a.delivery == nil {
				scenario.Unmeasured++
			}
			if a.retentionScore() > 0 {
				scenario.Proven++
				// Exploration can only promote unmeasured exits.
				if position[name] > limit {
					scenario.Promoted[a.endpoint] = true
				}
			}
		}
		if scenario.Eligible > limit {
			// The selector takes the best eligible histories first. All
			// reservations are thus present in the selected proven count.
			scenario.Reserved = min(slots, scenario.Proven)
		}
		out = append(out, scenario)
	}
	return out, nil
}
