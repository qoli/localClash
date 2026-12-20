package smartobserve

import (
	"encoding/json"
	"math"
	"testing"
	"time"

	"localclash/internal/logarchive"
	"localclash/internal/smartexternal"
)

func TestIndependentDeliveryUsesEpisodeFenceNotGrowingUpperOrdinal(t *testing.T) {
	now := timestamp(t, "2026-12-10T07:00:00+08:00")
	p := &adviceProfile{windows: map[uint64]*BandwidthRewardEvidence{}}
	for i := uint64(1); i <= 2; i++ {
		at := now.Add((time.Duration(i) - 6) * time.Second)
		p.windows[i] = &BandwidthRewardEvidence{Sequence: i, FirstFlow: i, LastFlow: i, Start: at.Add(-time.Second), At: at, Duration: "1s", Download: 1000}
	}
	before := recentEpisodes(p, now)
	at := now.Add(-3 * time.Second)
	p.windows[3] = &BandwidthRewardEvidence{Sequence: 3, FirstFlow: 2, LastFlow: 3, Start: at.Add(-time.Second), At: at, Duration: "1s", Download: 2000}
	overlap := recentEpisodes(p, now)
	if len(overlap) != 2 || before[1].upperFlow != 2 || overlap[1].upperFlow != 3 {
		t.Fatal("fixture did not grow the same episode")
	}
	old := explainRelativeComparison([]string{"peer"}, before, before, 0, time.Time{}, true)
	next := explainRelativeComparison([]string{"peer"}, overlap, before, 0, time.Time{}, true)
	a := AdviceRow{Comparisons: []RelativeComparison{old}}
	b := AdviceRow{Comparisons: []RelativeComparison{next}}
	change := decisionChange(a, true, decisionHistory{at: now}, b, now)
	if change.NewIndependentDelivery || !change.IndependentDeliveryKnown {
		t.Fatalf("same episode mislabeled: %+v", change)
	}
	at = now.Add(-2 * time.Second)
	p.windows[4] = &BandwidthRewardEvidence{Sequence: 4, FirstFlow: 4, LastFlow: 4, Start: at.Add(-time.Second), At: at, Duration: "1s", Download: 1000}
	fresh := recentEpisodes(p, now)
	b.Comparisons = []RelativeComparison{explainRelativeComparison([]string{"peer"}, fresh, before, 0, time.Time{}, true)}
	change = decisionChange(AdviceRow{Comparisons: []RelativeComparison{next}}, true, decisionHistory{at: now}, b, now)
	if !change.NewOwnIndependentDelivery || change.NewPeerIndependentDelivery {
		t.Fatalf("new episode not scoped to own path: %+v", change)
	}
}

func TestUnchangedProofCannotProduceFloatingPointScoreRise(t *testing.T) {
	now := timestamp(t, "2026-12-10T07:00:00+08:00")
	c := RelativeComparison{OwnFirstFlow: [2]uint64{1, 2}, OwnFlow: [2]uint64{1, 2},
		PeerFirstFlow: [2]uint64{3, 4}, PeerFlow: [2]uint64{3, 4},
		OwnStart:  [2]time.Time{now.Add(-20 * time.Second), now.Add(-10 * time.Second)},
		PeerStart: [2]time.Time{now.Add(-20 * time.Second), now.Add(-10 * time.Second)}, PeerChain: []string{"peer"}}
	old := AdviceRow{Entry: smartexternal.Entry{RawPoints: .2, Points: .2 * math.Exp2(-10.0/1200),
		EvidenceAt: now.Add(-10 * time.Second), ExpiresAt: now.Add(290 * time.Second)}, Comparisons: []RelativeComparison{c}}
	next := old
	next.Points = .2 * math.Exp2(-40.0/1200)
	change := decisionChange(old, true, decisionHistory{at: now}, next, now.Add(30*time.Second))
	if change.PreviousPoints == nil || *change.PreviousPoints != next.Points || change.IncreaseWithoutNewIndependentDelivery {
		t.Fatalf("double decay fabricated a rise: %+v", change)
	}
}

func TestSnapshotManifestDetectsWholeMissingDecisionAndNeutralCoverage(t *testing.T) {
	now := timestamp(t, "2026-12-10T07:00:00+08:00")
	batches, _ := decisionInputs(t, now)
	advice, snapshot := decisionAdvice(now, batches)
	parts := new(decisionHistory).record(advice, snapshot)
	applied := true
	m := makeDecisionManifest(advice, snapshot, parts, &applied, "controller_acknowledged_snapshot")
	complete, _ := assembleDecisions(parts)
	got := replaySnapshotCoverage([]DecisionManifest{m}, parts, complete)
	if len(got) != 1 || !got[0].Complete || m.SnapshotAppliedAtAck == nil || !*m.SnapshotAppliedAtAck {
		t.Fatalf("manifest not confirmed: %+v", got)
	}
	var missing []DecisionRecord
	for _, r := range parts {
		if r.Chains[0] != "A" {
			missing = append(missing, r)
		}
	}
	complete, incomplete := assembleDecisions(missing)
	if incomplete != 0 {
		t.Fatal("fixture must omit a whole decision, not individual parts")
	}
	if replaySnapshotCoverage([]DecisionManifest{m}, missing, complete)[0].Complete {
		t.Fatal("whole missing decision hidden by individually complete parts")
	}
	for i := range advice.RelativeRows {
		advice.RelativeRows[i].Comparisons = nil
		advice.RelativeRows[i].Points = 0
		advice.RelativeRows[i].Eligibility = "needs_comparison"
	}
	snapshot = advice.RelativeSnapshot(snapshot.Identity, 0)
	parts = new(decisionHistory).record(advice, snapshot)
	m = makeDecisionManifest(advice, snapshot, parts, nil, "reconstructed_receipt_clock")
	if m.ExpectedDecisions != 0 || m.ExpectedParts != 0 || m.IntentionallySkippedCurrentNeutral == nil ||
		*m.IntentionallySkippedCurrentNeutral != len(snapshot.Entries) || m.SnapshotAppliedAtAck != nil ||
		!replaySnapshotCoverage([]DecisionManifest{m}, nil, nil)[0].Complete {
		t.Fatalf("zero comparison not explicit: %+v", m)
	}
}

func TestRecordedReplayJoinsLookbackButRejectsFutureAndTransitionEntries(t *testing.T) {
	now := timestamp(t, "2026-12-10T07:00:00+08:00")
	batches, _ := decisionInputs(t, now)
	advice, snapshot := decisionAdvice(now, batches)
	parts := new(decisionHistory).record(advice, snapshot)
	var records []logarchive.Record
	entry := ""
	for _, part := range parts {
		message, _ := decisionMessage(part)
		records = append(records, logarchive.Record{ReceivedAt: now, Kind: "log", Message: message})
		if part.Chains[0] == "A" {
			entry = part.EntryID
		}
	}
	receipt := func(at time.Time, id string, rev uint64) {
		payload := map[string]any{"schema_version": 1, "event": "external_reward_selected", "at": at,
			"runtime_id": "runtime", "configuration_id": "config", "core_version": "test-core",
			"entry_id": id, "revision": rev, "applied": true, "winner_recheck": "relative_advantage",
			"selection_comparison": map[string]any{"rank_changed": true}}
		data, _ := json.Marshal(payload)
		records = append(records, logarchive.Record{ReceivedAt: at, Kind: "log", Message: ExternalRewardPrefix + string(data)})
	}
	receipt(now.Add(time.Second), entry, 1)
	future := parts[0]
	future.At = now.Add(3 * time.Second)
	future.DecisionID = "future"
	future.EntryID = "future"
	future.PartCount, future.PartIndex = 1, 0
	message, _ := decisionMessage(future)
	records = append(records, logarchive.Record{ReceivedAt: future.At, Kind: "log", Message: message})
	receipt(now.Add(2*time.Second), "future", 1)
	transition := future
	transition.At = now.Add(time.Second)
	transition.DecisionID, transition.EntryID = "transition", "transition"
	transition.InSnapshot = false
	message, _ = decisionMessage(transition)
	records = append(records, logarchive.Record{ReceivedAt: transition.At, Kind: "log", Message: message})
	receipt(now.Add(2*time.Second), "transition", 1)
	report, err := ReplayRewards(writeDecisionArchive(t, records), "", ReplayOptions{Since: now.Add(time.Second), Until: now.Add(4 * time.Second), IncludeRows: true})
	if err != nil {
		t.Fatal(err)
	}
	if report.SelectedReceipts != 3 || report.ReceiptsWithEvidence != 1 || report.LookbackDecisionsUsed != 1 || report.CurrentRankChanged != 3 {
		t.Fatalf("incorrect decision/time/revision scope: %+v", report)
	}
}

func TestReconstructionRevalidationLatestOccurredEventAndFuturePending(t *testing.T) {
	now := timestamp(t, "2026-12-10T07:00:00+08:00")
	_, base := decisionInputs(t, now)
	for _, future := range []bool{false, true} {
		t.Run(map[bool]string{false: "past_threshold", true: "future_threshold"}[future], func(t *testing.T) {
			events := append([]Event{}, base...)
			for i, age := range []time.Duration{12 * time.Second, 15 * time.Second} {
				e := base[5]
				e.At, e.ReceivedAt = now.Add(age), now.Add(age)
				tc := *e.Traffic
				tc.BatchSequence = uint64(i + 7)
				tc.Windows = []TrafficWindow{{Sequence: uint64(i + 7), FirstFlow: uint64(i + 7), LastFlow: uint64(i + 7),
					Start: e.At.Add(-time.Second), At: e.At, Duration: "1s", Download: 39_000_000, Connections: 1}}
				e.Traffic = &tc
				e.ID = digest([]any{"fresh", i})
				events = append(events, e)
			}
			threshold := now.Add(-5 * time.Second)
			if future {
				threshold = now.Add(5 * time.Second)
			}
			rev := smartexternal.Revocation{SourceIP: "192.0.2.10", AddressFamily: "ipv4", Destination: "www.figma.com",
				Network: "tcp", Group: "smart", Node: "A", At: threshold, Until: threshold.Add(5 * time.Minute), FlowID: "flow"}
			start := Event{RuntimeID: "runtime", ConfigurationID: "config", CoreVersion: "test-core", At: threshold, ReceivedAt: now.Add(-4 * time.Second), Revocation: &rev}
			restored := start
			rev2 := rev
			rev2.Until = now.Add(10 * time.Second)
			restored.Revocation = &rev2
			restored.At = now.Add(10 * time.Second)
			restored.ReceivedAt = now.Add(-2 * time.Second)
			lateOld := start
			lateOld.At = now.Add(5 * time.Second)
			lateOld.ReceivedAt = now.Add(20 * time.Second)
			parts, _, _ := reconstructedDecisions(events, []Event{start, restored, lateOld}, serviceResolver{}, ReplayOptions{Since: now, Until: now.Add(31 * time.Second)})
			complete, _ := assembleDecisions(parts)
			firstPositive, lastPositive := false, false
			for _, d := range complete {
				if d.Chains[0] != "A" {
					continue
				}
				if d.At.Equal(now) && d.Points > 0 {
					firstPositive = true
				}
				if d.At.Equal(now.Add(30*time.Second)) && d.Points > 0 {
					lastPositive = true
				}
			}
			if firstPositive != future || !lastPositive {
				t.Fatalf("pending/latest revalidation not respected: first=%v last=%v", firstPositive, lastPositive)
			}
		})
	}
}

func TestRecordedRankChangesUsePublishedWinnerRecheckWireField(t *testing.T) {
	now := timestamp(t, "2026-12-10T07:00:00+08:00")
	var records []logarchive.Record
	for i, kind := range []string{"relative_advantage", "alternative_trial", "preferred_dial_fallback"} {
		payload := map[string]any{"schema_version": 1, "event": "external_reward_selected", "at": now.Add(time.Duration(i) * time.Second),
			"runtime_id": "runtime", "configuration_id": "config", "core_version": "test-core",
			"applied": kind == "relative_advantage", "winner_recheck": kind,
			"selection_comparison": map[string]any{"rank_changed": true, "trial": kind == "alternative_trial"}}
		data, _ := json.Marshal(payload)
		records = append(records, logarchive.Record{ReceivedAt: now, Kind: "log", Message: ExternalRewardPrefix + string(data)})
	}
	report, err := ReplayRewards(writeDecisionArchive(t, records), "", ReplayOptions{})
	if err != nil || report.CurrentRankChanged != 1 || report.ObservedRankChangedAll != 3 {
		t.Fatalf("real wire roles mixed or dropped: %+v %v", report, err)
	}
}
