package smartobserve

import (
	"testing"

	"localclash/internal/smartexternal"
)

func TestRequestImpactKeepsHistoricalSelectionSeparate(t *testing.T) {
	makeEvent := func(host string, points float64) Event {
		return Event{Destination: host, ExternalReward: &ExternalRewardObservation{
			Applied: true, WinnerRecheck: "relative_advantage", EffectivePoints: points, Chains: []string{"exit", "smart"},
			SelectionComparison: &smartexternal.SelectionComparison{RankChanged: true, WeightedFirst: "exit"},
		}}
	}
	legacy := makeEvent("api.telegram.org", .125)
	recorded := makeEvent("web.telegram.org", .0625)
	r := recorded.ExternalReward
	factor := .25
	r.RequestPurpose, r.RequestFactor, r.RequestPolicyVersion = "communication", &factor, smartexternal.RequestPolicyVersion
	r.SelectionComparison.FullRewardFirst = "other"
	invalid := makeEvent("web.telegram.org", .0625)
	invalid.ExternalReward.RequestPurpose = "communication"
	blob := makeEvent("example.blob.core.windows.net", .125)
	blob.ExternalReward.Chains = append(blob.ExternalReward.Chains, githubRequestGroup)
	trial := makeEvent("example.org", .1)
	trial.ExternalReward.SelectionComparison.Trial = true
	got := replayRequestImpact([]Event{legacy, recorded, invalid, blob, trial}, nil)
	if got.Selections != 5 || got.Unusable != 2 || len(got.Purposes) != 2 || got.Purposes["download"].CandidateMedian != .125 {
		t.Fatal(got)
	}
	chat := got.Purposes["communication"]
	if chat.RecordedPolicies != 1 || chat.FullMedian != .1875 || chat.CandidateMedian != .046875 || chat.FullRankComparisons != 1 || chat.FullRankChanges != 1 || chat.RecordedRankChanges != 2 || r.EffectivePoints != .0625 {
		t.Fatal(chat)
	}
	if replayRequestImpact(nil, nil) != nil {
		t.Fatal("empty receipts generated a comparison")
	}
}

func TestRequestImpactJoinsOnlyRecordedFullRankComparisons(t *testing.T) {
	factor := .5
	var events []Event
	var rows []SelectionOutcomeRow
	for _, id := range []string{"same", "changed", "legacy"} {
		r := &ExternalRewardObservation{Applied: true, WinnerRecheck: "relative_advantage", EffectivePoints: .04, Chains: []string{"exit", "smart"}, SelectionComparison: &smartexternal.SelectionComparison{FullRewardFirst: id, WeightedFirst: "same"}}
		if id != "legacy" {
			r.RequestFactor = &factor
			r.RequestPolicyVersion = smartexternal.RequestPolicyVersion
			r.RequestPurpose = "general"
		}
		events = append(events, Event{ID: id, Destination: "x.example", ExternalReward: r})
		w := SelectionOutcomeWindow{Seconds: 30}
		if id == "changed" {
			w.DownloadBytes = new(uint64)
			w.UploadBytes = new(uint64)
		}
		rows = append(rows, SelectionOutcomeRow{ReceiptID: id, Horizons: []SelectionOutcomeWindow{w}})
	}
	row := replayRequestImpact(events, rows).Purposes["general"]
	if row.Selections != 3 || row.FullRankChanges != 1 || len(row.FullRankOutcomes) != 1 || row.FullRankOutcomes[0].RankChanged.Zero != 1 || row.FullRankOutcomes[0].RankUnchanged.Unknown != 1 || row.FullRankOutcomes[0].RankChanged.Receipts != 1 {
		t.Fatal(row)
	}
}
