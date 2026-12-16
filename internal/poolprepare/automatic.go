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
	Eligible int
	Names    []string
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

// SelectAutomatic reuses the full group's existing health checks and the same
// subscription/dialer fingerprints as the communication-test worker. It issues
// no probes. Aliases of one connection compete for a single slot.
func SelectAutomatic(ctx context.Context, input poolcontract.Input, reader JSONReader, previous []string, now time.Time) (AutomaticSelection, error) {
	var result AutomaticSelection
	source, err := NewCandidateSource(input, SourceSpec{Kind: "mihomo", WeightGroup: poolcontract.FullGroup}, reader)
	if err != nil {
		return result, err
	}
	var snapshot struct {
		Proxies map[string]struct {
			runtimeProxy
			Endpoint      string           `json:"smartEndpointID"`
			Delivery      *deliveryHistory `json:"smartHistory"`
			FallbackGroup string           `json:"fallbackGroup"`
			FallbackOn    []string         `json:"fallbackOn"`
		} `json:"proxies"`
	}
	if err := reader.ReadJSON(ctx, "/proxies", &snapshot); err != nil {
		return result, err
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
		return result, errors.New("loaded Smart groups do not confirm the automatic fallback policy")
	}
	names, err := proxyprobe.SelectableNames(input.Proxies)
	if err != nil {
		return result, err
	}
	members := make(map[string]bool, len(full.All))
	for _, name := range full.All {
		members[name] = true
	}
	if len(names) != len(full.All) || len(names) != len(members) {
		return result, errors.New("incomplete Smart full group")
	}
	for _, name := range names {
		p, ok := snapshot.Proxies[name]
		if !members[name] || !ok || p.Type == "" || p.Name != name || p.All != nil {
			return result, errors.New("Smart inventory differs from the selectable subscription")
		}
	}
	// Weights are an optional tie-breaker. The Smart store may still be cold.
	if err := source.readWeights(ctx); err != nil && ctx.Err() != nil {
		return result, ctx.Err()
	}
	incumbents := make(map[string]bool, len(previous))
	for _, name := range previous {
		incumbents[name] = true
	}
	var ranked []availability
	unknown := false
	for _, candidate := range source.candidates {
		var best availability
		for _, name := range candidate.Names {
			p := snapshot.Proxies[name]
			if !leafType(p.Type) {
				return result, errors.New("Smart subscription exit is no longer a leaf proxy")
			}
			score, observed := recentAvailability(p.Extra[poolcontract.HealthCheckURL], now)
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
			if w := source.weights[name]; !math.IsNaN(w) && !math.IsInf(w, 0) {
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
	if len(ranked) == 0 && (unknown || len(source.candidates) == 0) {
		return result, ErrNoHealthHistory
	}
	return automaticMembership(ranked, poolcontract.AutomaticLimit), nil
}
