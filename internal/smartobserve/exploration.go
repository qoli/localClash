package smartobserve

import "slices"

// DialStats covers ordinary awarded preferences and exploration separately.
// Only selections with a recorded winner have receipts. A fallback is an
// alternate winner, not necessarily a failure of the first dial.
type DialStats struct {
	Influence *RankInfluence          `json:"rank_influence,omitempty"`
	TCPWaits  map[int64]*TCPWaitStats `json:"tcp_trial_wait_by_cap_ms,omitempty"`
	// Conditional on a delivered channel. Requests with no winner have no receipt.
	RankChanged                    *RankDialStats    `json:"rank_changed,omitempty"`
	RankUnchanged                  *RankDialStats    `json:"rank_unchanged,omitempty"`
	UDPIdentified                  int               `json:"udp_identified_trials,omitempty"`
	UDPDeferred                    int               `json:"udp_trials_with_deprioritized_candidates,omitempty"`
	UDPOrder                       *UDPOrderStats    `json:"udp_deprioritization,omitempty"`
	UDPLatency                     []UDPLatencyStats `json:"udp_latency_shadow,omitempty"`
	Selections                     int               `json:"selections"`
	Fallbacks                      int               `json:"fallbacks"`
	DuplicateReceipts              int               `json:"duplicate_receipts"`
	FallbackReasons                map[string]int    `json:"fallback_reasons"`
	PreferredSelection             TimingSummary     `json:"preferred_selection_ms"`
	FallbackSelection              TimingSummary     `json:"fallback_selection_ms"`
	PreferredAttemptBeforeFallback TimingSummary     `json:"preferred_attempt_before_fallback_ms"`
	FallbackStart                  TimingSummary     `json:"fallback_start_ms"`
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

// Dial results split by ordinary pre-dial ranking. Only preferred wins
// contribute to the corresponding SelectionOutcomeHorizon byte totals.
type RankDialStats struct {
	PreferredOutcomes []PreferredDelivery `json:"preferred_outcomes,omitempty"`
	Selections        int                 `json:"selections"`
	PreferredWins     int                 `json:"preferred_wins"`
	PreferredShare    float64             `json:"preferred_share_of_delivered"`
	Elapsed           TimingSummary       `json:"selection_ms"`
}

type PreferredDelivery struct {
	Seconds int `json:"seconds"`
	SelectionOutcomeTotals
}

// Reuse the original scope partitions. Partitioning traffic again by ranking
// could count the same interval for two neighboring requests.
func summarizePreferredDelivery(protocols map[string]*DialStats, rows []SelectionOutcomeRow) {
	for _, r := range rows {
		d := protocols[r.Network]
		if d == nil || r.RankChanged == nil {
			continue
		}
		b := d.RankUnchanged
		if *r.RankChanged {
			b = d.RankChanged
		}
		if b == nil {
			continue
		}
		for i, w := range r.Horizons {
			if i == len(b.PreferredOutcomes) {
				b.PreferredOutcomes = append(b.PreferredOutcomes, PreferredDelivery{Seconds: w.Seconds})
			}
			b.PreferredOutcomes[i].add(w)
		}
	}
}

type dialCollector struct {
	udp       map[udpEndpoint][]udpAttempt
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
	if t.ordinary {
		if c.Weights != nil || c.PreferredEvidence != nil && c.PreferredEvidence.Reuse != nil {
			if s.Influence == nil {
				s.Influence = new(RankInfluence)
			}
			s.Influence.add(c)
		}
		bucket := &s.RankUnchanged
		if c.RankChanged {
			bucket = &s.RankChanged
		}
		if *bucket == nil {
			*bucket = &RankDialStats{}
		}
		b := *bucket
		b.Selections++
		if !fallback {
			b.PreferredWins++
		}
		b.Elapsed.add(c.SelectionElapsedMS)
	} else if e.Network == "tcp" {
		s.addTCPWait(c, fallback)
	} else if e.Network == "udp" {
		if c.UDPPreferredID != "" && c.UDPWinnerID != "" {
			s.UDPIdentified++
			t.recordUDPAttempt(e, fallback)
		}
		if c.UDPDeprioritized > 0 {
			s.UDPDeferred++
			if s.UDPOrder == nil {
				s.UDPOrder = &UDPOrderStats{}
			}
			switch {
			case c.UDPFirstBeforeID == "" || c.UDPPreferredID == "":
				s.UDPOrder.Unknown++
			case c.UDPFirstBeforeID == c.UDPPreferredID:
				s.UDPOrder.Unchanged++
			default:
				s.UDPOrder.Changed++
				if fallback {
					s.UDPOrder.ChangedFallbacks++
				}
			}
		}
	}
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
	if len(t.udp) > 0 {
		t.protocols["udp"].UDPLatency = summarizeUDPLatency(t.udp)
	}
	for _, s := range t.protocols {
		for _, w := range s.TCPWaits {
			w.PrimaryBaseline.finish()
			w.EarlierBy.finish()
			w.HeadStart.finish()
			w.Elapsed.finish()
		}
		for _, b := range []*RankDialStats{s.RankChanged, s.RankUnchanged} {
			if b != nil {
				b.PreferredShare = float64(b.PreferredWins) / float64(b.Selections)
				b.Elapsed.finish()
			}
		}
		s.PreferredSelection.finish()
		s.FallbackSelection.finish()
		s.PreferredAttemptBeforeFallback.finish()
		s.FallbackStart.finish()
	}
	return t.protocols
}
