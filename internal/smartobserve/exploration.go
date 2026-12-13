package smartobserve

import "slices"

// DialStats covers ordinary awarded preferences and exploration separately.
// Only selections with a recorded winner have receipts. A fallback is an
// alternate winner, not necessarily a failure of the first dial.
type DialStats struct {
	Selections                     int            `json:"selections"`
	Fallbacks                      int            `json:"fallbacks"`
	DuplicateReceipts              int            `json:"duplicate_receipts"`
	FallbackReasons                map[string]int `json:"fallback_reasons"`
	PreferredSelection             TimingSummary  `json:"preferred_selection_ms"`
	FallbackSelection              TimingSummary  `json:"fallback_selection_ms"`
	PreferredAttemptBeforeFallback TimingSummary  `json:"preferred_attempt_before_fallback_ms"`
	FallbackStart                  TimingSummary  `json:"fallback_start_ms"`
}

// Percentiles use nearest rank over measured samples only. Missing legacy
// timings remain absent; a measured zero is included.
type TimingSummary struct {
	Samples int    `json:"samples"`
	P50     *int64 `json:"p50,omitempty"`
	P95     *int64 `json:"p95,omitempty"`
	values  []int64
}

func (s *TimingSummary) add(value *int64) {
	if value != nil && *value >= 0 {
		s.values = append(s.values, *value)
	}
}

func (s *TimingSummary) finish() {
	n := len(s.values)
	if n == 0 {
		return
	}
	slices.Sort(s.values)
	s.Samples = n
	p50, p95 := s.values[(n-1)/2], s.values[(95*n-1)/100]
	s.P50, s.P95 = &p50, &p95
	s.values = nil
}

type dialCollector struct {
	ordinary  bool
	fallbacks []Event
	seen      map[string]bool
	protocols map[string]*DialStats
}

func (t *dialCollector) add(e Event, includeRows bool) {
	r := e.ExternalReward
	if r == nil || e.Event != "external_reward_selected" || (e.Network != "tcp" && e.Network != "udp") {
		return
	}
	c := r.SelectionComparison
	if c == nil || t.ordinary == c.Trial {
		return
	}
	fallback := r.WinnerRecheck == "preferred_dial_fallback"
	if fallback {
		if r.Applied {
			return
		}
	} else if t.ordinary {
		if !isAppliedSelection(e) {
			return
		}
	} else if r.Applied || r.WinnerRecheck != "alternative_trial" {
		return
	}
	if t.seen == nil {
		t.seen = map[string]bool{}
		t.protocols = map[string]*DialStats{}
	}
	s := t.protocols[e.Network]
	if s == nil {
		s = &DialStats{FallbackReasons: map[string]int{}}
		t.protocols[e.Network] = s
	}
	key := digest([]string{e.ID, e.CoreVersion, e.Network})
	if t.seen[key] {
		s.DuplicateReceipts++
		return
	}
	t.seen[key] = true
	s.Selections++
	if !fallback {
		s.PreferredSelection.add(c.SelectionElapsedMS)
		return
	}
	s.Fallbacks++
	if includeRows && t.ordinary {
		t.fallbacks = append(t.fallbacks, e)
	}
	reason := c.FallbackReason
	switch reason {
	case "preferred_error", "preferred_request_error", "preferred_attempt_timeout", "preferred_canceled", "preferred_cooldown", "preferred_race_lost":
	default:
		reason = "unknown"
	}
	s.FallbackReasons[reason]++
	s.FallbackSelection.add(c.SelectionElapsedMS)
	s.PreferredAttemptBeforeFallback.add(c.PreferredAttemptMS)
	s.FallbackStart.add(c.FallbackElapsedMS)
}

func (t *dialCollector) finish() map[string]*DialStats {
	for _, s := range t.protocols {
		s.PreferredSelection.finish()
		s.FallbackSelection.finish()
		s.PreferredAttemptBeforeFallback.finish()
		s.FallbackStart.finish()
	}
	return t.protocols
}
