package smartobserve

import (
	"slices"
	"time"

	"localclash/internal/smartexternal"
)

// A clock counts once regardless of the number of entries accepted. Proofs
// count once across revisions. Neither count is a connection or a dial win.
type BandwidthCoverage struct {
	Basis        string         `json:"basis"`
	Clocks       int            `json:"complete_apply_clocks"`
	ExcludedGaps int            `json:"excluded_gap_clocks"`
	Known        int            `json:"known_positive_clocks"`
	Unclassified int            `json:"unclassified_positive_clocks"`
	Added        int            `json:"additional_positive_clocks"`
	BelowFloor   int            `json:"unclassified_below_floor_entries"`
	UniqueProofs map[string]int `json:"unique_positive_proofs_by_qualification"`
	MaxBonus     float64        `json:"max_unclassified_bonus_before_request_factor"`
}

func compareBandwidthCoverage(snapshots []ReplaySnapshot, traffic, withdrawals []Event, gaps []time.Time, resolver serviceResolver, options ReplayOptions) (*BandwidthCoverage, error) {
	events, err := uniqueShadowTraffic(traffic)
	if err != nil {
		return nil, err
	}
	replay := bandwidthReplay{pending: replayBandwidthBatches(events, options.Until)}
	out := &BandwidthCoverage{Basis: "offline_received_batches_at_recorded_snapshot_times_before_request_factor", UniqueProofs: map[string]int{}}
	proofs := map[string]bool{}
	roles := defaultHostRoles()
	for _, s := range snapshots {
		if !s.Complete || s.Mode != "apply" || s.SnapshotAppliedAtAck == nil || !*s.SnapshotAppliedAtAck || s.At.Before(options.Since) || !s.At.Before(options.Until) {
			continue
		}
		if slices.ContainsFunc(gaps, func(g time.Time) bool { return !g.After(s.At) && g.After(s.At.Add(-smartexternal.Lifetime)) }) {
			out.ExcludedGaps++
			continue
		}
		out.Clocks++
		recent, _ := replay.inputs(s.At)
		replay.report.Clocks++
		rev := map[smartexternal.Identity][]smartexternal.Revocation{}
		for _, e := range currentShadowWithdrawals(withdrawals, s.At, options.Until) {
			id := smartexternal.Identity{CoreVersion: e.CoreVersion, RuntimeID: e.RuntimeID, ConfigurationID: e.ConfigurationID}
			rev[id] = append(rev[id], *e.Revocation)
		}
		advice := buildAdvice(recent, resolver, s.At, rev)
		advice.scoreBandwidth(buildBandwidthCandidates(recent, resolver, roles, s.At, rev))
		advice.forController(smartexternal.Status{Identity: s.Identity, SupportsEndpointID: s.EndpointMode})
		var known, extra bool
		for _, row := range advice.BandwidthRows {
			if row.Identity != s.Identity || row.Bandwidth == nil || row.Eligibility != "eligible" {
				continue
			}
			b := row.Bandwidth
			if b.Qualification == "" {
				known = known || row.Points > 0
				continue
			}
			if row.Points == 0 {
				out.BelowFloor++
				continue
			}
			extra = true
			out.MaxBonus = max(out.MaxBonus, row.Points)
			if !proofs[b.ProofID] {
				out.UniqueProofs[b.Qualification]++
				proofs[b.ProofID] = true
			}
		}
		if known {
			out.Known++
		}
		if extra {
			out.Unclassified++
			if !known {
				out.Added++
			}
		}
	}
	return out, nil
}
