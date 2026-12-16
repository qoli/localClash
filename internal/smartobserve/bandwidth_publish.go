package smartobserve

import (
	"math"
	"time"

	"localclash/internal/smartexternal"
)

// The model tag is local. Smart continues to validate the existing apply wire
// contract, including the original evidence clock, expiry and exact host.
const bandwidthModel = "bandwidth_delivery_v1"
const minimumBandwidthReward = 0.02

// BandwidthAudit explains an award even when there was no second exit. Keep
// the inputs separate from the old four-transfer comparison and the PUT body.
type BandwidthAudit struct {
	Qualification         string                       `json:"qualification,omitempty"`
	ProofID               string                       `json:"proof_id"`
	Start                 time.Time                    `json:"start"`
	At                    time.Time                    `json:"at"`
	ReceivedAt            time.Time                    `json:"received_at"`
	ScoringBytesPerSecond float64                      `json:"scoring_bytes_per_second"`
	Ticks                 int                          `json:"ticks"`
	DownloadBytes         int64                        `json:"download_bytes"`
	Duration              string                       `json:"measured_duration"`
	BytesPerSecond        float64                      `json:"bytes_per_second"`
	Confidence            float64                      `json:"confidence"`
	RelativeBonus         float64                      `json:"relative_bonus"`
	EventIDs              []string                     `json:"event_ids"`
	Comparison            *BandwidthComparisonEvidence `json:"peer,omitempty"`
	MinimumPoints         float64                      `json:"minimum_points"`
}

func (a BandwidthAudit) points(at, now time.Time) float64 {
	if now.Before(at) || !now.Before(at.Add(smartexternal.Lifetime)) {
		return 0
	}
	raw := bandwidthPoints(a.ScoringBytesPerSecond, a.Confidence) / 100 * (1 + a.RelativeBonus)
	points := raw * math.Exp2(-now.Sub(at).Seconds()/smartexternal.HalfLife.Seconds())
	if points < a.MinimumPoints {
		return 0
	}
	return points
}

func (r *AdviceResult) scoreBandwidth(candidates []BandwidthCandidate) {
	index := make(map[string]BandwidthCandidate, len(candidates))
	for _, c := range candidates {
		index[c.ID] = c
	}
	r.ScoringModel = bandwidthModel
	r.BandwidthRows = make([]AdviceRow, 0, len(r.RelativeRows))
	for _, row := range r.RelativeRows {
		// Keep the confirmation flow and neutral entries used for exploration.
		// The legacy comparison can still explain a difference in the audit,
		// but cannot create an award, even when there is no qualified host.
		row.Points, row.RawPoints = 0, 0
		c, ok := index[row.ID]
		if ok && (c.Identity == row.Identity || c.EndpointID != "" && c.EndpointID == row.EndpointID && c.RuntimeID == row.RuntimeID) && row.Eligibility != "scope_unknown" && row.Eligibility != "not_proxy_evidence" {
			confirm := row.ConfirmationFlow
			// Store one proof for the actual award, without repeating it for
			// each unrelated legacy comparison.
			row.Comparison, row.Comparisons = nil, nil
			row.Entry = c.Entry
			row.Identity = c.Identity
			row.ConfirmationFlow = confirm
			row.Eligibility = "eligible"
			row.Bandwidth = &BandwidthAudit{
				Qualification: c.Qualification, ProofID: c.Evidence.ID, Start: c.Evidence.Start, At: c.Evidence.At, ReceivedAt: c.Evidence.ReceivedAt,
				Ticks: c.Evidence.Ticks, DownloadBytes: c.Evidence.DownloadBytes, Duration: c.Evidence.Duration,
				BytesPerSecond: c.Evidence.BytesPerSecond, ScoringBytesPerSecond: c.ScoringBytesPerSecond, Confidence: c.Confidence, RelativeBonus: c.RelativeBonus,
				EventIDs: c.Evidence.EventIDs, Comparison: c.Comparison, MinimumPoints: minimumBandwidthReward,
			}
			row.Freshness, _ = deliveryFreshness(row.EvidenceAt, r.AsOf)
			if row.Points < minimumBandwidthReward {
				row.RawPoints, row.Points = 0, 0
			}
		}
		r.BandwidthRows = append(r.BandwidthRows, row)
	}
}

// Legacy audit reconstruction intentionally uses the original relative model.
func (r AdviceResult) decisionRows() []AdviceRow {
	if r.ScoringModel == bandwidthModel {
		return r.BandwidthRows
	}
	return r.RelativeRows
}

// Peer freshness changes on every poll. Compare proof identities so that a
// clock advance is not reported as another delivery.
func sameBandwidthProof(a, b *BandwidthAudit) bool {
	if a == nil || b == nil {
		return a == b
	}
	if a.ProofID != b.ProofID {
		return false
	}
	if a.Comparison == nil || b.Comparison == nil {
		return a.Comparison == b.Comparison
	}
	return a.Comparison.Evidence.ID == b.Comparison.Evidence.ID
}
