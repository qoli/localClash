package smartobserve

// PublishedCoverage describes the recorded controller ACKs. Offline input
// reconstruction may see different batches and must not supply these counts.
// Empty through Positive are mutually exclusive, in increasing priority.
type PublishedCoverage struct {
	Clocks         int `json:"complete_applied_snapshots"`
	Empty          int `json:"no_decisions"`
	NoProof        int `json:"no_eligible_bandwidth_proof"`
	BelowFloor     int `json:"below_floor_only"`
	Positive       int `json:"positive"`
	Known          int `json:"known_positive"`
	Unclassified   int `json:"unclassified_positive"`
	PositiveProofs int `json:"distinct_positive_proofs"`
	Decayed        int `json:"below_floor_after_decay_only"`
}

// A proof that would pass at acquisition but not at publication isolates
// decay from insufficient initial throughput/confidence. It is a subset of
// BelowFloor, not a reason to change the threshold.
func publishedCoverage(snapshots []ReplaySnapshot, decisions []RewardDecision, options ReplayOptions) *PublishedCoverage {
	type state struct{ rows, proof, decayed, known, unclassified bool }
	clocks := map[string]*state{}
	for _, s := range snapshots {
		if !s.Complete || s.Mode != "apply" || s.ScoringModel != bandwidthModel || s.SnapshotAppliedAtAck == nil || !*s.SnapshotAppliedAtAck || s.At.Before(options.Since) || (!options.Until.IsZero() && !s.At.Before(options.Until)) {
			continue
		}
		clocks[decisionKey(s.Identity, s.Revision, "")] = &state{}
	}
	if len(clocks) == 0 {
		return nil
	}
	proofs := map[string]bool{}
	for _, d := range decisions {
		c := clocks[decisionKey(d.Identity, d.Revision, "")]
		if c == nil {
			continue
		}
		c.rows = true
		b := d.Bandwidth
		if !d.InSnapshot || d.Eligibility != "eligible" || b == nil {
			continue
		}
		c.proof = true
		if d.Points <= 0 {
			if b.points(d.EvidenceAt, d.EvidenceAt) > 0 {
				c.decayed = true
			}
			continue
		}
		if b.Qualification == "" {
			c.known = true
		} else {
			c.unclassified = true
		}
		if b.ProofID != "" {
			proofs[b.ProofID] = true
		}
	}
	out := &PublishedCoverage{Clocks: len(clocks), PositiveProofs: len(proofs)}
	for _, c := range clocks {
		switch {
		case c.known || c.unclassified:
			out.Positive++
			if c.known {
				out.Known++
			}
			if c.unclassified {
				out.Unclassified++
			}
		case c.proof:
			out.BelowFloor++
			if c.decayed {
				out.Decayed++
			}
		case c.rows:
			out.NoProof++
		default:
			out.Empty++
		}
	}
	return out
}
