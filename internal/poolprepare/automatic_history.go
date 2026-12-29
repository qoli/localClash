package poolprepare

import (
	"cmp"
	"math"
	"slices"
)

// Only the endpoint-aware controller supplies these five-minute counters.
// A first download on a flow is a success. Bytes continuing on it are volume,
// not another success. Explicit transport failures with no reply count once.
type deliveryHistory struct {
	TCP          uint64 `json:"tcp"`
	UDP          uint64 `json:"udp"`
	Failures     uint64 `json:"failures"`
	Bytes        int64  `json:"bytes"`
	Destinations int    `json:"destinations"`
}

func (h *deliveryHistory) valid() bool {
	if h == nil || h.TCP > math.MaxUint32 || h.UDP > math.MaxUint32 || h.Failures > math.MaxUint32 || h.Bytes < 0 || h.Destinations < 0 || h.Destinations > 64 {
		return false
	}
	return h.TCP+h.UDP <= uint64(h.Bytes) && (h.Bytes > 0 || h.Failures > 0)
}

// Only recent, reliable delivery earns one of the few protected places.
// Cap all three contributions. A busy client or a single long transfer must
// not permanently crowd out unmeasured exits. The health check remains a gate.
func (a availability) retentionScore() float64 {
	h := a.delivery
	if !h.valid() || a.total <= 0 {
		return 0
	}
	successes := h.TCP + h.UDP
	if successes == 0 || successes < 2 && h.Bytes < 1<<20 || h.Failures > successes {
		return 0
	}
	reliability := (float64(successes) + 1) / (float64(successes+h.Failures) + 2)
	health := float64(a.success) / float64(a.total)
	activity := math.Log2(1+float64(min(successes, 31))) / 5
	diversity := float64(min(h.Destinations, 4)) / 4
	volume := math.Log2(1+float64(min(h.Bytes, 31<<20))/(1<<20)) / 5
	return health * reliability * (activity + diversity + volume)
}

// Only overflow needs protection. Keep a ceiling even if a subscription
// supplies hundreds of active exits. Unused places stay open to ordinary rank.
const automaticHistorySlots = 24

func historyBudget(limit int) int {
	return min(automaticHistorySlots, limit/6)
}

func automaticMembership(ranked []availability, limit int) AutomaticSelection {
	return selectWithHistory(ranked, limit, historyBudget(limit))
}

func selectWithHistory(ranked []availability, limit, protected int) AutomaticSelection {
	slices.SortFunc(ranked, compareAvailability)
	// Different subscription keys can still describe one authenticated exit.
	seen := map[string]bool{}
	ranked = slices.DeleteFunc(ranked, func(a availability) bool {
		if a.endpoint == "" {
			return false
		}
		if seen[a.endpoint] {
			return true
		}
		seen[a.endpoint] = true
		return false
	})
	out := AutomaticSelection{Eligible: len(ranked)}
	if limit <= 0 {
		return out
	}
	keep := make([]bool, len(ranked))
	free := min(len(ranked), limit)
	reserve := func(i int) {
		if free > 0 && !keep[i] {
			keep[i] = true
			free--
		}
	}
	if free < len(ranked) && protected > 0 {
		type candidate struct {
			i     int
			score float64
		}
		var proven []candidate
		for i, a := range ranked {
			if score := a.retentionScore(); score > 0 {
				proven = append(proven, candidate{i, score})
			}
		}
		slices.SortStableFunc(proven, func(a, b candidate) int {
			return cmp.Compare(b.score, a.score)
		})
		for _, c := range proven[:min(len(proven), protected)] {
			reserve(c.i)
		}
		// Guarantee healthy, unmeasured exits at least 10 percent if available.
		// Fill those places in ordinary availability order, without active probes.
		if len(proven) > 0 {
			left := (limit + 9) / 10
			for i, a := range ranked {
				if left == 0 || free == 0 {
					break
				}
				if a.endpoint != "" && a.delivery == nil {
					reserve(i)
					left--
				}
			}
		}
	}
	for i, a := range ranked {
		reserve(i)
		if keep[i] {
			out.Names = append(out.Names, a.name)
		}
	}
	return out
}
