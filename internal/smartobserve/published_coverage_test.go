package smartobserve

import (
	"testing"
	"time"
)

func TestPublishedCoverageCountsEachRecordedClockOnce(t *testing.T) {
	at := capabilityClock
	yes, no := true, false
	var clocks []ReplaySnapshot
	var records []RewardDecision
	for i := 1; i <= 9; i++ {
		m := DecisionManifest{Mode: "apply", ScoringModel: bandwidthModel, At: at, Revision: uint64(i), SnapshotAppliedAtAck: &yes}
		switch i {
		case 6:
			m.SnapshotAppliedAtAck = nil
		case 7:
			m.SnapshotAppliedAtAck = &no
		case 8:
			m.At = at.Add(time.Minute)
		}
		clocks = append(clocks, ReplaySnapshot{DecisionManifest: m, Complete: i != 9})
	}
	add := func(rev uint64, proof *BandwidthAudit, points float64) {
		records = append(records, RewardDecision{DecisionRecord: DecisionRecord{Revision: rev, InSnapshot: true, Eligibility: "eligible", EvidenceAt: at.Add(-time.Minute), Points: points, Bandwidth: proof}})
	}
	weak := &BandwidthAudit{ProofID: "weak", MinimumPoints: minimumBandwidthReward, ScoringBytesPerSecond: 100, Confidence: 1}
	decayed := &BandwidthAudit{ProofID: "prior", MinimumPoints: minimumBandwidthReward, ScoringBytesPerSecond: 20e6, Confidence: .034}
	b := &BandwidthAudit{ProofID: "known"}
	add(2, nil, 0)
	add(3, weak, 0)
	add(4, decayed, 0)
	add(5, weak, 0)
	add(5, b, .2)
	add(5, b, .2)
	add(5, &BandwidthAudit{Qualification: unclassifiedSustained, ProofID: "unknown"}, .1)
	got := publishedCoverage(clocks, records, ReplayOptions{Since: at, Until: at.Add(time.Minute)})
	want := PublishedCoverage{Clocks: 5, Empty: 1, NoProof: 1, BelowFloor: 2, Decayed: 1, Positive: 1, Known: 1, Unclassified: 1, PositiveProofs: 2}
	if got == nil || *got != want {
		t.Fatalf("coverage %+v", got)
	}
}

func TestObservedDownloadRateExcludesUnknown(t *testing.T) {
	var totals SelectionOutcomeTotals
	totals.add(SelectionOutcomeWindow{})
	if totals.PositiveShare != nil {
		t.Fatal("missing is not zero")
	}
	zero, bytes := uint64(0), uint64(123)
	totals.add(SelectionOutcomeWindow{DownloadBytes: &zero, UploadBytes: &zero})
	totals.add(SelectionOutcomeWindow{DownloadBytes: &bytes, UploadBytes: &zero})
	if *totals.PositiveShare != .5 || totals.Unknown != 1 || *totals.DownloadBytes != 123 {
		t.Fatal(totals)
	}
}
