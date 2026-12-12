package smartobserve

import (
	"math"
	"slices"

	"localclash/internal/smartexternal"
)

// RequestImpact holds the historical choice fixed. A receipt does not contain
// enough information to re-run the native race or infer another exit's bytes.
type RequestImpact struct {
	PolicyVersion string                    `json:"policy_version"`
	Selections    int                       `json:"selections"`
	Unusable      int                       `json:"unusable_receipts"`
	Purposes      map[string]*PurposeImpact `json:"by_purpose"`
}

type PurposeImpact struct {
	// Rank here compares full bonus with the recorded purpose-adjusted bonus.
	// SelectionOutcomes instead compares unweighted and adjusted preference.
	FullRankOutcomes []SelectionOutcomeHorizon `json:"full_vs_adjusted_outcomes,omitempty"`

	Selections          int     `json:"selections"`
	Factor              float64 `json:"factor"`
	RecordedPolicies    int     `json:"recorded_policies"`
	FullMedian          float64 `json:"median_full_bonus"`
	CandidateMedian     float64 `json:"median_candidate_bonus"`
	RecordedRankChanges int     `json:"recorded_rank_changes"`
	FullRankComparisons int     `json:"recorded_full_rank_comparisons"`
	FullRankChanges     int     `json:"recorded_full_rank_changes"`
}

// Ordinary applied selections are deduplicated by the outcome reader.
// Legacy receipts report the full bonus. New receipts already include the
// factor, so recover the unscaled bonus before simulating the current policy.
func replayRequestImpact(events []Event, outcomes []SelectionOutcomeRow) *RequestImpact {
	if len(events) == 0 {
		return nil
	}
	p := defaultRequestPolicy()
	out := &RequestImpact{PolicyVersion: p.Version, Selections: len(events), Purposes: map[string]*PurposeImpact{}}
	samples := map[string][]float64{}
	for i, e := range events {
		r := e.ExternalReward
		if r == nil || len(r.Chains) < 2 || !r.Applied || r.WinnerRecheck != "relative_advantage" || r.EffectivePoints <= 0 || math.IsNaN(r.EffectivePoints) || math.IsInf(r.EffectivePoints, 0) {
			out.Unusable++
			continue
		}
		c := r.SelectionComparison
		if c != nil && c.Trial {
			out.Unusable++
			continue
		}
		points := r.EffectivePoints
		recorded := r.RequestPolicyVersion != "" || r.RequestFactor != nil || r.RequestPurpose != ""
		if recorded {
			if r.RequestPolicyVersion != smartexternal.RequestPolicyVersion || r.RequestFactor == nil || !(*r.RequestFactor > 0 && *r.RequestFactor <= 1) || r.RequestPurpose == "" {
				out.Unusable++
				continue
			}
			points /= *r.RequestFactor
		}
		if points >= 1 {
			out.Unusable++
			continue
		}
		purpose, factor := p.Match(e.Destination, r.Chains[1:])
		if out.Purposes[purpose] == nil {
			out.Purposes[purpose] = &PurposeImpact{Factor: factor}
		}
		row := out.Purposes[purpose]
		row.Selections++
		samples[purpose] = append(samples[purpose], points)
		if recorded {
			row.RecordedPolicies++
		}
		if c == nil {
			continue
		}
		if c.RankChanged {
			row.RecordedRankChanges++
		}
		if !recorded || c.FullRewardFirst == "" || c.WeightedFirst == "" {
			continue
		}
		row.FullRankComparisons++
		changed := c.FullRewardFirst != c.WeightedFirst
		if changed {
			row.FullRankChanges++
		}
		// Use the already partitioned windows. Regrouping receipts before
		// attributing traffic would reuse bytes across neighboring requests.
		if i < len(outcomes) && outcomes[i].ReceiptID == e.ID {
			row.addFullRankOutcome(outcomes[i], changed)
		}
	}
	for purpose, values := range samples {
		slices.Sort(values)
		row := out.Purposes[purpose]
		row.FullMedian = (values[(len(values)-1)/2] + values[len(values)/2]) / 2
		row.CandidateMedian = row.FullMedian * row.Factor
	}
	return out
}

func (p *PurposeImpact) addFullRankOutcome(row SelectionOutcomeRow, changed bool) {
	for i, w := range row.Horizons {
		if i == len(p.FullRankOutcomes) {
			p.FullRankOutcomes = append(p.FullRankOutcomes, SelectionOutcomeHorizon{Seconds: w.Seconds})
		}
		h := &p.FullRankOutcomes[i]
		if changed {
			h.RankChanged.add(w)
		} else {
			h.RankUnchanged.add(w)
		}
	}
}

func isRequestPolicyHandoff(e Event) bool {
	r := e.ExternalReward
	if r == nil || r.Applied || r.WinnerRecheck != "request_policy_native" || r.RequestPolicyVersion != smartexternal.RequestPolicyVersion || r.RequestPurpose == "" {
		return false
	}
	c := r.SelectionComparison
	return c != nil && !c.Trial && c.WeightedFirst != "" && c.FullRewardFirst != "" && c.FullRewardFirst != c.WeightedFirst
}
