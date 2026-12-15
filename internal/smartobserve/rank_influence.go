package smartobserve

import (
	"math"

	"localclash/internal/smartexternal"
)

// These counts describe the ordinary preference, even when the dial fell
// back. Missing historical fields leave the corresponding denominator at zero.
type RankInfluence struct {
	WeightSamples  int     `json:"weight_samples"`
	LeadSamples    int     `json:"native_lead_samples"`
	MeanNativeLead float64 `json:"mean_native_lead"`
	RankChanges    int     `json:"rank_changes_with_weights"`
	MeanNativeGap  float64 `json:"mean_native_gap_on_rank_change,omitempty"`
	MaxNativeRank  int     `json:"largest_promoted_rank,omitempty"`
	ReuseSamples   int     `json:"reuse_samples"`
	Reused         int     `json:"reused_proof"`
	MaxPriorUses   int     `json:"max_prior_uses_30s"`
	Discounted     int     `json:"discounted_preferences"`
	Displaced      int     `json:"displaced_proofs"`
	ChangedFirst   int     `json:"repeat_changed_first"`
}

func (s *RankInfluence) add(c *smartexternal.SelectionComparison) {
	if w := c.Weights; w != nil && w.Candidates >= 1 &&
		w.NativeFirstWeightedRank >= 1 && w.NativeFirstWeightedRank <= w.Candidates &&
		w.WeightedFirstNativeRank >= 1 && w.WeightedFirstNativeRank <= w.Candidates &&
		w.NativeFirst >= w.WeightedFirstNative && w.WeightedFirstScore >= w.NativeFirst &&
		w.NativeGap >= 0 && math.Abs(w.NativeGap-(w.NativeFirst-w.WeightedFirstNative)) <= 1e-10 &&
		c.UnweightedFirst != "" && c.WeightedFirst != "" && c.RankChanged == (c.UnweightedFirst != c.WeightedFirst) {
		s.WeightSamples++
		if w.Candidates >= 2 && w.NativeSecond != nil && w.NativeLead != nil && *w.NativeLead >= 0 &&
			math.Abs(*w.NativeLead-(w.NativeFirst-*w.NativeSecond)) <= 1e-10 {
			s.LeadSamples++
			s.MeanNativeLead += (*w.NativeLead - s.MeanNativeLead) / float64(s.LeadSamples)
		}
		if c.RankChanged {
			s.RankChanges++
			s.MeanNativeGap += (w.NativeGap - s.MeanNativeGap) / float64(s.RankChanges)
			s.MaxNativeRank = max(s.MaxNativeRank, w.WeightedFirstNativeRank)
		}
		if w.DisplacedEvidence != nil && w.BeforeRepeatFirst != "" {
			s.Displaced++
			if w.BeforeRepeatFirst != c.WeightedFirst {
				s.ChangedFirst++
			}
		}
	}
	if p := c.PreferredEvidence; p != nil && p.Reuse != nil {
		r := p.Reuse
		if r.ProofID == "" || r.Uses < r.DestinationUses || r.DestinationUses < 0 || r.Factor <= 0 || r.Factor > 1 {
			return
		}
		s.ReuseSamples++
		if r.Uses > 0 {
			s.Reused++
		}
		s.MaxPriorUses = max(s.MaxPriorUses, r.Uses)
		if r.Factor < 1 {
			s.Discounted++
		}
	}
}

func repeatNativeHandoff(e Event) bool {
	r := e.ExternalReward
	if e.Event != "external_reward_observed" || r == nil || r.Applied || (r.WinnerRecheck != "repeat_discount_native" && r.WinnerRecheck != "request_policy_native") {
		return false
	}
	c := r.SelectionComparison
	return c != nil && !c.Trial && c.Weights != nil && c.Weights.DisplacedEvidence != nil &&
		c.WeightedFirst != "" && c.Weights.BeforeRepeatFirst != "" && c.Weights.BeforeRepeatFirst != c.WeightedFirst
}

// Split delivered TCP trials by scheduled cap. A shorter deadline can force
// the same actual head start under multiple caps, so count it separately.
type TCPWaitStats struct {
	Selections    int           `json:"selections"`
	BudgetLimited int           `json:"budget_limited"`
	Rechecks      int           `json:"rechecks"`
	RaceLosses    int           `json:"race_losses"`
	Fallbacks     int           `json:"fallbacks"`
	HeadStart     TimingSummary `json:"head_start_ms"`
	Elapsed       TimingSummary `json:"selection_ms"`
}

func (s *DialStats) addTCPWait(c *smartexternal.SelectionComparison, fallback bool) {
	p := c.TCPWait
	if p == nil || (p.CapMS != 1500 && p.CapMS != 1750 && p.CapMS != 2000) ||
		p.HeadStartMS < 0 || p.HeadStartMS > p.CapMS || p.Samples < 0 || p.RaceLosses < 0 || p.RaceLosses > p.Samples {
		return
	}
	if s.TCPWaits == nil {
		s.TCPWaits = map[int64]*TCPWaitStats{}
	}
	if s.TCPWaits[p.CapMS] == nil {
		s.TCPWaits[p.CapMS] = &TCPWaitStats{}
	}
	b := s.TCPWaits[p.CapMS]
	b.Selections++
	if p.HeadStartMS < p.CapMS {
		b.BudgetLimited++
	}
	if p.Recheck {
		b.Rechecks++
	}
	if fallback {
		b.Fallbacks++
		if c.FallbackReason == "preferred_race_lost" {
			b.RaceLosses++
		}
	}
	b.HeadStart.add(&p.HeadStartMS)
	b.Elapsed.add(c.SelectionElapsedMS)
}
