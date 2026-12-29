package poolprepare

import (
	"cmp"
	"context"
	"errors"
	"math"
	"slices"
	"strings"
	"time"

	"localclash/internal/poolcontract"
	"localclash/internal/proxyprobe"
	"localclash/internal/smartexternal"
)

// AutomaticSelection is a membership decision, never a service qualification.
// Preserve the previous provider when the controller has no usable snapshot.
type AutomaticSelection struct {
	Eligible  int
	Names     []string
	Excluded  int
	Probes    []AutomaticExit
	Inventory map[string]bool
}

type AutomaticExit struct {
	Name, ID      string
	DeliveryScore float64
}

var ErrNoHealthHistory = errors.New("waiting for fresh Smart health history")

type availability struct {
	endpoint        string
	delivery        *deliveryHistory
	name            string
	success, total  int
	latency, weight float64
}

func compareAvailability(a, b availability) int {
	return cmp.Or(
		cmp.Compare(b.success*a.total, a.success*b.total),
		cmp.Compare(a.latency, b.latency),
		cmp.Compare(b.weight, a.weight),
		strings.Compare(a.name, b.name),
	)
}

// Only the configured health URL is evidence. An unrelated successful request
// or a generic alive=true on a never-tested proxy cannot admit an exit.
func recentAvailability(history URLHistory, now time.Time) (availability, bool) {
	var latest DelayObservation
	var delays []uint16
	var score availability
	for _, item := range history.History {
		age := now.Sub(item.Time)
		if item.Time.IsZero() || age < 0 || age > 5*time.Minute {
			continue
		}
		if !item.Time.Before(latest.Time) {
			latest = item
		}
		score.total++
		if item.Delay > 0 {
			delays = append(delays, item.Delay)
		}
	}
	if latest.Time.IsZero() || now.Sub(latest.Time) > 3*time.Minute {
		return availability{}, false
	}
	if !history.Alive || latest.Delay == 0 {
		return availability{}, true
	}
	slices.Sort(delays)
	score.success = len(delays)
	score.latency = (float64(delays[(len(delays)-1)/2]) + float64(delays[len(delays)/2])) / 2
	return score, true
}

type automaticSnapshot struct {
	source  *Source
	at      time.Time
	Proxies map[string]automaticProxy `json:"proxies"`
}

type automaticProxy struct {
	runtimeProxy
	Endpoint      string           `json:"smartEndpointID"`
	Delivery      *deliveryHistory `json:"smartHistory"`
	FallbackGroup string           `json:"fallbackGroup"`
	FallbackOn    []string         `json:"fallbackOn"`
}

func readAutomaticSnapshot(ctx context.Context, input poolcontract.Input, reader JSONReader, now time.Time) (automaticSnapshot, error) {
	var snapshot automaticSnapshot
	source, err := NewCandidateSource(input, SourceSpec{Kind: "mihomo", WeightGroup: poolcontract.FullGroup}, reader)
	if err != nil {
		return snapshot, err
	}
	if err := reader.ReadJSON(ctx, "/proxies", &snapshot); err != nil {
		return snapshot, err
	}
	// Timestamp after the complete response, so a new observation recorded
	// during a large inventory read is not mistaken for a future timestamp.
	if now.IsZero() {
		now = time.Now()
	}
	primary := snapshot.Proxies[poolcontract.AutomaticGroup]
	full := snapshot.Proxies[poolcontract.FullGroup]
	if !strings.EqualFold(primary.Type, "smart") || !strings.EqualFold(full.Type, "smart") ||
		primary.FallbackGroup != poolcontract.FullGroup || !slices.Equal(primary.FallbackOn, poolcontract.FallbackOn()) {
		return snapshot, errors.New("loaded Smart groups do not confirm the automatic fallback policy")
	}
	names, err := proxyprobe.SelectableNames(input.Proxies)
	if err != nil {
		return snapshot, err
	}
	members := make(map[string]bool, len(full.All))
	for _, name := range full.All {
		members[name] = true
	}
	if len(names) != len(full.All) || len(names) != len(members) {
		return snapshot, errors.New("incomplete Smart full group")
	}
	for _, name := range names {
		p, ok := snapshot.Proxies[name]
		if !members[name] || !ok || p.Type == "" || p.Name != name || p.All != nil {
			return snapshot, errors.New("Smart inventory differs from the selectable subscription")
		}
		if _, candidate := source.byName[name]; candidate && !leafType(p.Type) {
			return snapshot, errors.New("Smart subscription exit is no longer a leaf proxy")
		}
	}
	// Weights are an optional tie-breaker. The Smart store may still be cold.
	if err := source.readWeights(ctx); err != nil && ctx.Err() != nil {
		return snapshot, ctx.Err()
	}
	snapshot.source, snapshot.at = source, now
	return snapshot, nil
}

// SelectAutomatic reuses the full group's existing health checks and the same
// subscription/dialer fingerprints as the communication-test worker. It issues
// no probes. Aliases of one connection compete for a single slot.
func SelectAutomatic(ctx context.Context, input poolcontract.Input, reader JSONReader, previous []string, now time.Time) (AutomaticSelection, error) {
	return SelectAutomaticWithBlacklist(ctx, input, reader, previous, now, nil)
}

// Exclude before applying the cap so healthy alternatives can fill vacated slots.
// A missing Smart ID uses the subscription and dialer fingerprint, never the display name.
func SelectAutomaticWithBlacklist(ctx context.Context, input poolcontract.Input, reader JSONReader, previous []string, now time.Time, blocked map[string]bool) (AutomaticSelection, error) {
	snapshot, err := readAutomaticSnapshot(ctx, input, reader, now)
	if err != nil {
		return AutomaticSelection{}, err
	}
	ranked, err := rankAutomatic(snapshot.source.candidates, previous, snapshot.at, snapshot.signal)
	if err != nil {
		return AutomaticSelection{}, err
	}
	ids := make(map[string]string, len(snapshot.source.byName))
	inventory := make(map[string]bool, len(snapshot.source.byName))
	for name := range snapshot.source.byName {
		id := snapshot.blacklistKey(name)
		ids[name] = id
		inventory[id] = true
	}
	var retest []AutomaticExit
	seen := make(map[string]bool)
	scores := make(map[string]float64)
	slices.SortFunc(ranked, compareAvailability)
	ranked = slices.DeleteFunc(ranked, func(a availability) bool {
		id := ids[a.name]
		if blocked[id] {
			if !seen[id] {
				retest = append(retest, AutomaticExit{Name: a.name, ID: id, DeliveryScore: a.retentionScore()})
				seen[id] = true
			}
			return true
		}
		scores[a.name] = a.retentionScore()
		return false
	})
	out := automaticMembership(ranked, poolcontract.AutomaticLimit)
	out.Excluded = len(retest)
	out.Inventory = inventory
	for _, name := range out.Names {
		out.Probes = append(out.Probes, AutomaticExit{Name: name, ID: ids[name], DeliveryScore: scores[name]})
	}
	out.Probes = append(out.Probes, retest...)
	return out, nil
}

func (snapshot automaticSnapshot) blacklistKey(name string) string {
	if id := snapshot.Proxies[name].Endpoint; smartexternal.ValidEndpointID(id) {
		return id
	}
	return "definition:" + snapshot.source.candidates[snapshot.source.byName[name]].ID
}

type automaticSignal struct {
	Health   URLHistory       `json:"health"`
	Endpoint string           `json:"endpoint_id,omitempty"`
	Delivery *deliveryHistory `json:"delivery,omitempty"`
	Weight   float64          `json:"weight"`
}

func (snapshot automaticSnapshot) signal(name string) automaticSignal {
	p := snapshot.Proxies[name]
	return automaticSignal{p.Extra[poolcontract.HealthCheckURL], p.Endpoint, p.Delivery, snapshot.source.weights[name]}
}

func rankAutomatic(candidates []Candidate, previous []string, now time.Time, signal func(string) automaticSignal) ([]availability, error) {
	incumbents := make(map[string]bool, len(previous))
	for _, name := range previous {
		incumbents[name] = true
	}
	var ranked []availability
	unknown := false
	for _, candidate := range candidates {
		var best availability
		for _, name := range candidate.Names {
			p := signal(name)
			score, observed := recentAvailability(p.Health, now)
			if !observed {
				unknown = true
				continue
			}
			if score.success == 0 {
				continue
			}
			score.name = name
			if smartexternal.ValidEndpointID(p.Endpoint) {
				score.endpoint = p.Endpoint
				if p.Delivery.valid() {
					score.delivery = p.Delivery
				}
			}
			if w := p.Weight; !math.IsNaN(w) && !math.IsInf(w, 0) {
				score.weight = w
			}
			if incumbents[name] {
				// Avoid rotating adapters for a small latency fluctuation.
				score.latency *= 0.9
			}
			if best.name == "" || compareAvailability(score, best) < 0 {
				best = score
			}
		}
		if best.name != "" {
			ranked = append(ranked, best)
		}
	}
	if len(ranked) == 0 && (unknown || len(candidates) == 0) {
		return nil, ErrNoHealthHistory
	}
	return ranked, nil
}
