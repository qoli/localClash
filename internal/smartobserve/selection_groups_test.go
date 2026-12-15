package smartobserve

import (
	"reflect"
	"testing"
	"time"

	"localclash/internal/logarchive"
	"localclash/internal/smartexternal"
)

func TestSelectionGroupsJoinByProofAndPartitionByScope(t *testing.T) {
	at := capabilityClock
	id := smartexternal.Identity{RuntimeID: "runtime", ConfigurationID: "configuration", CoreVersion: "test-core"}
	var decisions []RewardDecision
	var snapshots []ReplaySnapshot
	ack := true
	for i, proof := range []string{"alpha", "alpha", "beta", "excluded"} {
		rev := uint64(i + 1)
		decisions = append(decisions, RewardDecision{DecisionRecord: DecisionRecord{At: at, Identity: id, Revision: rev, EntryID: "exit", InSnapshot: true, Points: .2, Network: "tcp", Chains: []string{"exit", "smart"}, Bandwidth: &BandwidthAudit{ProofID: proof}}})
		snapshots = append(snapshots, ReplaySnapshot{Complete: proof != "excluded", DecisionManifest: DecisionManifest{Identity: id, Mode: "apply", Revision: rev, SnapshotAppliedAtAck: &ack}})
	}
	index := publishedProofIndex(decisions, snapshots)
	makeEvent := func(sec int, revision uint64, host string, moved bool) Event {
		x := selectionTestReceiptAt(at.Add(time.Duration(sec)*time.Second), host, &smartexternal.SelectionComparison{PreferredNode: "exit", RankChanged: moved})
		x.Revision = revision
		e := x.Event
		e.ID = digest([]any{sec, host})
		e.ExternalReward = &x.ExternalRewardObservation
		return e
	}
	selections := []Event{
		makeEvent(1, 1, "one.test", true),
		makeEvent(2, 2, "one.test", true),
		makeEvent(5, 2, "two.test", false),
		makeEvent(10, 3, "one.test", false),
		makeEvent(40, 3, "one.test", true),
		makeEvent(41, 4, "one.test", true),
		makeEvent(42, 2, "one.test", true),
	}
	selections[6].ConfigurationID = "other"
	fallback := makeEvent(8, 2, "one.test", true)
	f := fallback.ExternalReward
	f.Applied, f.EntryID, f.WinnerRecheck, f.Chains = false, "different", "preferred_dial_fallback", []string{"different", "smart"}
	f.SelectionComparison.PreferredEvidence = &smartexternal.PreferredEvidence{EntryID: "exit"}
	c := newSelectionOutcomeCollector(selections, 0, nil, at.Add(2*time.Minute), time.Time{})
	for i, n := range []int64{-1, 9, 0, 3, -1, -1, 0} {
		if n < 0 {
			continue
		}
		for j := range c.rows[i].Horizons {
			addSelectionBytes(&c.rows[i].Horizons[j].DownloadBytes, uint64(n))
		}
	}
	g := c.groups(selections, []Event{fallback}, index, true)
	if g.All.Receipts != 7 || g.All.ByProof.Groups != 2 || g.All.ByProof.Unmatched != 2 || g.All.ByProof.Largest != 3 ||
		g.All.ByRequest.Groups != 4 || g.All.ByRequest.Largest != 3 || g.Fallbacks != 1 || g.UnmatchedFallbacks != 0 {
		t.Fatalf("bad grouping: %+v", g)
	}
	if len(g.Proofs) != 2 || g.Proofs[0].ProofID != "alpha" || g.Proofs[0].Applied != 3 || g.Proofs[0].RankChanged != 2 ||
		g.Proofs[0].Fallbacks != 1 || g.Proofs[0].ChangedRequests.Groups != 1 || g.RankChanged.Receipts != 5 ||
		g.RankChanged.ByProof.Groups != 2 || g.RankChanged.ByProof.Unmatched != 2 {
		t.Fatalf("changed cohort: %+v", g)
	}
	for _, h := range g.All.ByRequest.Horizons {
		if h.Unknown != 1 || h.Zero != 2 || h.Positive != 1 || h.Partial != 1 || *h.DownloadBytes != 12 || *h.PositiveShare != 1.0/3 {
			t.Fatalf("wrong coverage: %+v", h)
		}
	}
	for _, h := range g.RankChanged.ByProof.Horizons {
		if h.Unknown != 1 || h.Zero != 0 || h.Positive != 1 || h.Partial != 1 || *h.DownloadBytes != 9 || *h.PositiveShare != 1 {
			t.Fatalf("proof duplicated bytes: %+v", h)
		}
	}
	g.Proofs = nil
	if got := c.groups(selections, []Event{fallback}, index, false); !reflect.DeepEqual(g, got) {
		t.Fatal("summary depends on details")
	}
	c.gaps = []time.Time{selections[1].At.Add(time.Second)}
	if got := c.groups(selections, nil, index, false); got.All.ByRequest.Groups != 5 {
		t.Fatal("archive gap did not split episode")
	}
	f.SelectionComparison.PreferredEvidence.Reuse = &smartexternal.ProofReuse{ProofID: "beta"}
	if _, ok := index.match(fallback); ok {
		t.Fatal("contradictory proof joined")
	}
	if _, ok := publishedProofIndex(append(decisions, decisions[0]), snapshots).match(selections[0]); ok {
		t.Fatal("ambiguous entry joined")
	}
	ack = false
	if _, ok := publishedProofIndex(decisions, snapshots).match(selections[0]); ok {
		t.Fatal("unapplied snapshot joined")
	}
}

func TestReplayRepeatHandoffsAndAdaptiveWait(t *testing.T) {
	at := capabilityClock
	p := &smartexternal.PreferredEvidence{EntryID: "exit", Reuse: &smartexternal.ProofReuse{ProofID: "proof", Uses: 7, DestinationUses: 3, Factor: .5}}
	w := &smartexternal.RankWeights{Candidates: 3, NativeFirst: 1.05, WeightedFirstNative: 1, NativeGap: .05, WeightedFirstScore: 1.06, WeightedFirstNativeRank: 3, NativeFirstWeightedRank: 2, BeforeRepeatFirst: "previous", DisplacedEvidence: p}
	c := &smartexternal.SelectionComparison{UnweightedFirst: "native", WeightedFirst: "exit", RankChanged: true, PreferredNode: "exit", Weights: w, PreferredEvidence: p}
	selected := selectionTestReceiptAt(at, "one.test", c)
	native := selectionTestReceiptAt(at.Add(time.Second), "two.test", c)
	native.Applied, native.Event.Event, native.WinnerRecheck = false, "external_reward_observed", "repeat_discount_native"
	elapsed := int64(1510)
	trial := selectionTestReceiptAt(at.Add(2*time.Second), "three.test", &smartexternal.SelectionComparison{
		Trial: true, TCPWait: &smartexternal.TCPTrialWait{Samples: 8, RaceLosses: 5, CapMS: 1500, HeadStartMS: 1500}, FallbackReason: "preferred_race_lost", SelectionElapsedMS: &elapsed})
	trial.Applied, trial.WinnerRecheck = false, "preferred_dial_fallback"
	var records []logarchive.Record
	for _, x := range []selectionTestReceipt{selected, native, trial, trial, selected, native} {
		records = append(records, selectionTestRecord(t, x, ExternalRewardPrefix, x.At))
	}
	archive := writeDecisionArchive(t, records)
	for _, details := range []bool{false, true} {
		r, err := ReplayRewards(archive, "", ReplayOptions{IncludeRows: details})
		if err != nil {
			t.Fatal(err)
		}
		if r.RepeatNativeHandoffs != 1 || len(r.RequestPolicyNative) != 0 || r.SelectionOutcomes.AppliedReceipts != 1 || r.SelectionGroups.All.ByProof.Unmatched != 1 {
			t.Fatalf("native or proof attribution: %+v", r.SelectionGroups)
		}
		v := r.OrdinaryDials["tcp"].Influence
		if v == nil || v.RankChanges != 1 || v.MeanNativeGap != .05 || v.MaxNativeRank != 3 || v.ReuseSamples != 1 || v.Discounted != 1 || v.MaxPriorUses != 7 || v.ChangedFirst != 1 {
			t.Fatalf("influence: %+v", v)
		}
		b := r.Exploration["tcp"].TCPWaits[1500]
		if b == nil || b.Selections != 1 || b.RaceLosses != 1 || b.Fallbacks != 1 || b.BudgetLimited != 0 || *b.HeadStart.P50 != 1500 || *b.Elapsed.P95 != 1510 {
			t.Fatalf("adaptive wait: %+v", b)
		}
	}
}
