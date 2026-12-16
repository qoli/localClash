package smartobserve

import "time"

type CapabilityReplayComparison struct {
	Basis                  string                 `json:"basis"`
	Compared               int                    `json:"compared_decisions"`
	Missing                int                    `json:"decisions_missing_matching_traffic_or_evidence"`
	Changed                int                    `json:"changed_reward_values"`
	RecordedPositive       int                    `json:"recorded_positive_rewards"`
	CandidatePositive      int                    `json:"candidate_positive_rewards"`
	Rows                   []CapabilityComparison `json:"rows,omitempty"`
	CandidateWinnerChanges *int                   `json:"candidate_winner_changes"`
}

type CapabilityComparison struct {
	DecisionID      string    `json:"decision_id"`
	At              time.Time `json:"at"`
	ExitID          string    `json:"exit_id"`
	RecordedPoints  float64   `json:"recorded_relative_points_0_to_100"`
	CandidatePoints *float64  `json:"candidate_net_points_0_to_100"`
	Reasons         []string  `json:"reasons"`
}

func compareCapabilityReplay(events, gaps, withdrawals []Event, in shadowInputs, f Filter, decisions []ReplayRow, includeRows bool) (CapabilityReplayComparison, error) {
	out := CapabilityReplayComparison{Basis: "same_recorded_decision_clock_with_only_evidence_received_by_that_clock_not_candidate_winners"}
	var lastClock time.Time
	var scores map[string]CapabilityScore
	for _, d := range decisions {
		if d.LookbackOnly {
			continue
		}
		if !d.At.Equal(lastClock) {
			q, err := buildShadowQuality(events, gaps, withdrawals, in, f, d.At)
			if err != nil {
				return out, err
			}
			scores = map[string]CapabilityScore{}
			for _, row := range q.CapabilityScoring.Rows {
				scores[row.ID] = row
			}
			lastClock = d.At
		}
		row := CapabilityComparison{DecisionID: d.DecisionID, At: d.At, ExitID: capabilityExitID(d.Identity, d.Network, d.Chains, d.EndpointID), RecordedPoints: 100 * d.Points, Reasons: []string{}}
		if d.Points > 0 {
			out.RecordedPositive++
		}
		if candidate, ok := scores[row.ExitID]; ok {
			value := candidate.NetPoints
			row.CandidatePoints = &value
			out.Compared++
			if value > 0 {
				out.CandidatePositive++
			}
			if value != row.RecordedPoints {
				out.Changed++
			}
			for _, role := range candidate.Roles {
				row.Reasons = append(row.Reasons, role.Reasons...)
			}
			row.Reasons = sortedUnique(row.Reasons)
		} else {
			out.Missing++
			row.Reasons = append(row.Reasons, "matching_received_input_unavailable_or_filtered_not_zero_quality")
		}
		if includeRows {
			out.Rows = append(out.Rows, row)
		}
	}
	return out, nil
}
