package smartobserve

import (
	"slices"
	"time"
)

// Order compares two preferences before dialing. A later alternate winner
// cannot tell us how the original preference would have performed.
type UDPOrderStats struct {
	Changed          int `json:"first_changed"`
	Unchanged        int `json:"first_unchanged"`
	Unknown          int `json:"first_unknown"`
	ChangedFallbacks int `json:"fallbacks_after_change"`
}

// UDPLatencyStats describes delivered trials following a history of slow
// successful attempts and at least one timeout. It never feeds the selector.
type UDPLatencyStats struct {
	WindowHours    int           `json:"window_hours"`
	MinimumWins    int           `json:"minimum_measured_wins"`
	ThresholdMS    int64         `json:"minimum_p50_ms"`
	Endpoints      int           `json:"endpoint_groups"`
	PreferredWins  int           `json:"preferred_wins"`
	Timeouts       int           `json:"preferred_timeouts"`
	OtherFallbacks int           `json:"other_fallbacks"`
	Success        TimingSummary `json:"successful_attempt_ms"`
}

type udpEndpoint struct{ runtime, group, id string }
type udpAttempt struct {
	at                time.Time
	elapsed           *int64
	fallback, timeout bool
}

func (t *dialCollector) recordUDPAttempt(e Event, fallback bool) {
	r := e.ExternalReward
	c := r.SelectionComparison
	if e.RuntimeID == "" || len(r.Chains) < 2 || r.Chains[1] == "" {
		return
	}
	if t.udp == nil {
		t.udp = make(map[udpEndpoint][]udpAttempt)
	}
	k := udpEndpoint{e.RuntimeID, r.Chains[1], c.UDPPreferredID}
	t.udp[k] = append(t.udp[k], udpAttempt{
		at: e.At, elapsed: c.PreferredAttemptMS, fallback: fallback,
		timeout: fallback && c.FallbackReason == "preferred_attempt_timeout" && c.UDPPreferredID != c.UDPWinnerID,
	})
}

func summarizeUDPLatency(groups map[udpEndpoint][]udpAttempt) []UDPLatencyStats {
	stats := []UDPLatencyStats{{WindowHours: 2, MinimumWins: 3, ThresholdMS: 450}, {WindowHours: 6, MinimumWins: 3, ThresholdMS: 450}}
	for _, attempts := range groups {
		slices.SortFunc(attempts, func(a, b udpAttempt) int { return a.at.Compare(b.at) })
		for i := range stats {
			stats[i].addEndpoint(attempts)
		}
	}
	for i := range stats {
		stats[i].Success.finish()
	}
	return stats
}

func (s *UDPLatencyStats) addEndpoint(attempts []udpAttempt) {
	wins, slow, timeouts := 0, 0, 0
	adjust := func(a udpAttempt, delta int) {
		if a.timeout {
			timeouts += delta
		}
		if !a.fallback && a.elapsed != nil && *a.elapsed >= 0 {
			wins += delta
			if *a.elapsed >= s.ThresholdMS {
				slow += delta
			}
		}
	}
	counted := false
	left, right := 0, 0
	for _, a := range attempts {
		// Use only strictly earlier receipts, even when several have the same timestamp.
		for right < len(attempts) && attempts[right].at.Before(a.at) {
			adjust(attempts[right], 1)
			right++
		}
		cutoff := a.at.Add(-time.Duration(s.WindowHours) * time.Hour)
		for left < right && !attempts[left].at.After(cutoff) {
			adjust(attempts[left], -1)
			left++
		}
		// Nearest-rank P50 reaches the threshold iff a strict majority is slow.
		if wins < s.MinimumWins || 2*slow <= wins || timeouts == 0 {
			continue
		}
		if !counted {
			s.Endpoints++
			counted = true
		}
		switch {
		case a.timeout:
			s.Timeouts++
		case a.fallback:
			s.OtherFallbacks++
		default:
			s.PreferredWins++
			s.Success.add(a.elapsed)
		}
	}
}
