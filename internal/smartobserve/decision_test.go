package smartobserve

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"localclash/internal/logarchive"
	"localclash/internal/smartexternal"
)

func decisionInputs(t *testing.T, now time.Time) (map[string][]Event, []Event) {
	t.Helper()
	batches := map[string][]Event{}
	var events []Event
	for i, sample := range []struct {
		node  string
		age   time.Duration
		bytes int64
	}{
		{"C", 32 * time.Minute, 21_000_000}, {"C", 32*time.Minute - 5*time.Second, 21_000_000},
		{"B", 30 * time.Second, 26_000_000}, {"B", 25 * time.Second, 26_000_000},
		{"A", 20 * time.Second, 39_000_000}, {"A", 10 * time.Second, 39_000_000},
	} {
		at := now.Add(-sample.age)
		e := Event{SchemaVersion: 1, Event: "traffic_sample", At: at, CoreVersion: "test-core",
			SourceIP: "192.0.2.10", Destination: "www.figma.com", Network: "tcp", AddressFamily: "ipv4",
			Traffic: &TrafficSample{RuntimeID: "runtime", ConfigurationID: "config", BatchSequence: uint64(i + 1), PartCount: 1,
				Chains: []string{sample.node, "smart", "app"}, Windows: []TrafficWindow{{
					Sequence: uint64(i + 1), FirstFlow: uint64(i + 1), LastFlow: uint64(i + 1),
					Start: at.Add(-time.Second), At: at, Duration: "1s", Download: sample.bytes, Connections: 1}}}}
		data, _ := json.Marshal(e)
		parsed, err := Parse(TrafficPrefix+string(data), at, "test", "")
		if err != nil {
			t.Fatal(err)
		}
		batches[trafficBatchKey(*parsed)] = []Event{*parsed}
		events = append(events, *parsed)
	}
	return batches, events
}

func decisionAdvice(now time.Time, batches map[string][]Event) (AdviceResult, smartexternal.Snapshot) {
	advice := buildAdvice(batches, serviceResolver{}, now, nil)
	id := smartexternal.Identity{RuntimeID: "runtime", ConfigurationID: "config", CoreVersion: "test-core"}
	return advice, advice.RelativeSnapshot(id, 0)
}

func TestDecisionAuditPreservesPublishedFormulaAndPayload(t *testing.T) {
	now := timestamp(t, "2026-12-10T07:00:00+08:00")
	batches, _ := decisionInputs(t, now)
	advice, snapshot := decisionAdvice(now, batches)
	before, _ := json.Marshal(snapshot)
	history := new(decisionHistory)
	parts := history.record(advice, snapshot)
	complete, missing := assembleDecisions(parts)
	if missing != 0 || len(complete) != 3 {
		t.Fatalf("incomplete audit: %d %d", len(complete), missing)
	}
	after, _ := json.Marshal(snapshot)
	if string(before) != string(after) || snapshot.Mode != "apply" {
		t.Fatal("audit changed the live payload/mode")
	}
	for _, d := range complete {
		current, alternative, peers := replayPoints(d)
		if peers != 2 || current != d.Points {
			t.Fatalf("not an exact replay: %+v %f", d, current)
		}
		if d.Chains[0] == "A" {
			if math.Abs(current-.2*math.Exp2(-30.0/1200)) > 1e-14 || math.Abs(alternative-.3*math.Exp2(-32.0/20)) > 1e-14 {
				t.Fatalf("formula clocks or four rates wrong: %.16f %.16f", current, alternative)
			}
		} else if current != 0 || alternative != 0 {
			t.Fatal("overlapping/losing path received a bonus")
		}
		for _, c := range d.Comparisons {
			if !c.Comparable || c.Metric != "burst" || c.SampleIDs[0] == "" || c.OwnAt[0].IsZero() {
				t.Fatalf("missing raw proof: %+v", c)
			}
		}
	}
	for _, part := range parts {
		message, err := decisionMessage(part)
		if err != nil {
			t.Fatal(err)
		}
		wire, _ := json.Marshal(logarchive.Record{ReceivedAt: now, Kind: "log", Message: message})
		if len(wire) > 32<<10 {
			t.Fatal("ordinary comparison no longer fits the existing archive record")
		}
		e, err := Parse(message, now, "source", "")
		if err != nil || e.Decision == nil || !reflect.DeepEqual(*e.Decision, part) {
			t.Fatalf("decision log roundtrip: %v", err)
		}
	}
}

func TestDecisionChangeSeparatesExpiryAndNewDelivery(t *testing.T) {
	now := timestamp(t, "2026-12-10T07:00:00+08:00")
	batches, _ := decisionInputs(t, now)
	advice, snapshot := decisionAdvice(now, batches)
	history := new(decisionHistory)
	history.record(advice, snapshot)
	later := now.Add(61 * time.Second)
	advice, next := decisionAdvice(later, batches)
	next.BaseRevision, next.Revision = snapshot.Revision, snapshot.Revision+1
	complete, _ := assembleDecisions(history.record(advice, next))
	for _, d := range complete {
		if d.Chains[0] != "A" {
			continue
		}
		if !slices.Contains(d.Change.Reasons, "comparison_evidence_expired") || !d.Change.ComparisonSetChanged || d.Change.NewIndependentDelivery {
			t.Fatalf("expiry mislabeled as improved delivery: %+v", d.Change)
		}
	}
	// A binding old comparison can expire even without a new transport. This
	// observation flags the rise; it never suppresses or changes that live score.
	old := AdviceRow{Entry: smartexternal.Entry{Points: .1, EvidenceAt: now.Add(-32 * time.Minute), ExpiresAt: now.Add(60 * time.Second)},
		Comparisons: []RelativeComparison{
			{PeerChain: []string{"B"}, Comparable: true, EvidenceAt: now.Add(-32 * time.Minute), OwnFlow: [2]uint64{1, 2}},
			{PeerChain: []string{"C"}, Comparable: true, EvidenceAt: now.Add(-30 * time.Second), OwnFlow: [2]uint64{1, 2}}}}
	for i := range old.Comparisons {
		old.Comparisons[i].OwnFirstFlow = [2]uint64{1, 2}
		old.Comparisons[i].OwnFlow = [2]uint64{1, 2}
		old.Comparisons[i].PeerFirstFlow = [2]uint64{3, 4}
		old.Comparisons[i].PeerFlow = [2]uint64{3, 4}
		old.Comparisons[i].OwnStart = [2]time.Time{now.Add(-time.Minute), now.Add(-30 * time.Second)}
		old.Comparisons[i].PeerStart = old.Comparisons[i].OwnStart
	}
	row := old
	row.Points = .2
	row.Comparisons = old.Comparisons[1:]
	change := decisionChange(old, true, decisionHistory{at: now, revision: 1}, row, later)
	if !change.IncreaseWithoutNewIndependentDelivery || !slices.Contains(change.Reasons, "comparison_evidence_expired") {
		t.Fatalf("unexplained score increase hidden: %+v", change)
	}
	unknown := decisionChange(AdviceRow{}, true, decisionHistory{at: now}, row, later)
	if unknown.IncreaseWithoutNewIndependentDelivery {
		t.Fatal("missing independence history treated as proof of no new delivery")
	}
}

func TestDecisionAuditOmitsEmptyComparisonsButKeepsExitTransition(t *testing.T) {
	now := timestamp(t, "2026-12-10T07:00:00+08:00")
	batches, _ := decisionInputs(t, now)
	advice, snapshot := decisionAdvice(now, batches)
	history := new(decisionHistory)
	if got := history.record(advice, snapshot); len(got) != 6 {
		t.Fatal("full peer proof omitted")
	}
	for i := range advice.RelativeRows {
		advice.RelativeRows[i].Comparisons = nil
		advice.RelativeRows[i].Points = 0
		advice.RelativeRows[i].Eligibility = "needs_comparison"
	}
	snapshot = advice.RelativeSnapshot(snapshot.Identity, 1)
	exit := history.record(advice, snapshot)
	if len(exit) != 3 {
		t.Fatalf("comparison exit was not recorded exactly once: %d", len(exit))
	}
	snapshot = advice.RelativeSnapshot(snapshot.Identity, 2)
	if got := history.record(advice, snapshot); len(got) != 0 || history.withoutComparisons != 3 {
		t.Fatalf("unchanged empty comparisons kept duplicating: %d %d", len(got), history.withoutComparisons)
	}
}

func TestDecisionMultipartCoverageAndExactReceiptJoin(t *testing.T) {
	now := timestamp(t, "2026-12-10T07:00:00+08:00")
	batches, _ := decisionInputs(t, now)
	advice, snapshot := decisionAdvice(now, batches)
	parts := new(decisionHistory).record(advice, snapshot)
	var own []DecisionRecord
	for _, p := range parts {
		if p.Chains[0] == "A" {
			own = append(own, p)
		}
	}
	if _, missing := assembleDecisions(own[:1]); missing != 1 {
		t.Fatal("missing part accepted")
	}
	conflict := own[0]
	conflict.Points++
	bad := append(append([]DecisionRecord{}, own...), conflict)
	if out, missing := assembleDecisions(bad); missing != 1 || len(out) != 0 {
		t.Fatal("conflicting parts accepted")
	}
	dir := t.TempDir()
	for _, p := range own {
		message, _ := decisionMessage(p)
		e, err := Parse(message, now, "source", "")
		if err != nil {
			t.Fatal(err)
		}
		putStoredEvents(t, dir, *e)
	}
	for i := 0; i < 2; i++ {
		payload := map[string]any{"schema_version": 1, "event": "external_reward_selected", "at": now.Add(time.Duration(i+1) * time.Second),
			"runtime_id": "runtime", "configuration_id": "config", "core_version": "test-core", "source_ip": "192.0.2.10",
			"destination": "www.figma.com", "network": "tcp", "entry_id": own[0].EntryID, "revision": snapshot.Revision + uint64(i),
			"applied": true, "chains": []string{"A", "smart", "app"}}
		data, _ := json.Marshal(payload)
		e, err := Parse(ExternalRewardPrefix+string(data), now, "source", "")
		if err != nil {
			t.Fatal(err)
		}
		putStoredEvents(t, dir, *e)
	}
	result, err := Query(dir, Filter{Since: now.Add(time.Second), IncludeEvents: true}, now.Add(3*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	matched, unknown := 0, 0
	for _, e := range result.Events {
		if e.ExternalReward == nil {
			continue
		}
		if e.ExternalReward.DecisionEvidence != nil {
			matched++
			if len(e.ExternalReward.DecisionEvidence.Comparisons) != 2 {
				t.Fatal("partial comparison attached")
			}
		} else if slices.Contains(e.Missing, "reward_decision_evidence") {
			unknown++
		}
	}
	if matched != 1 || unknown != 1 {
		t.Fatalf("revision identity join leaked evidence: %d %d", matched, unknown)
	}
}

func writeDecisionArchive(t *testing.T, records []logarchive.Record) string {
	t.Helper()
	dir := t.TempDir()
	file, err := os.OpenFile(filepath.Join(dir, "mihomo-20261210T0700Z-test.jsonl"), os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	encoder := json.NewEncoder(file)
	for _, r := range records {
		if err := encoder.Encode(r); err != nil {
			t.Fatal(err)
		}
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestOfflineReplayRecordedAndReconstructedClocks(t *testing.T) {
	now := timestamp(t, "2026-12-10T07:00:00+08:00")
	batches, events := decisionInputs(t, now)
	advice, snapshot := decisionAdvice(now, batches)
	var records []logarchive.Record
	for _, p := range new(decisionHistory).record(advice, snapshot) {
		message, _ := decisionMessage(p)
		records = append(records, logarchive.Record{ReceivedAt: now, Kind: "log", Message: message})
	}
	dir := writeDecisionArchive(t, records)
	before, _ := os.ReadDir(dir)
	report, err := ReplayRewards(dir, t.TempDir(), ReplayOptions{IncludeRows: true})
	if err != nil || report.CompleteDecisions != 3 || report.ChangedScores != 1 || report.ReconstructionMismatches != 0 || report.CandidateWinnerChanges != nil {
		t.Fatalf("recorded replay: %+v %v", report, err)
	}
	after, _ := os.ReadDir(dir)
	if len(before) != len(after) {
		t.Fatal("offline replay wrote lock/cursor/database files")
	}
	records = nil
	for _, e := range events {
		data, _ := json.Marshal(e)
		records = append(records, logarchive.Record{ReceivedAt: e.ReceivedAt, Kind: "log", Message: TrafficPrefix + string(data)})
	}
	dir = writeDecisionArchive(t, records)
	if _, err := ReplayRewards(dir, "", ReplayOptions{Reconstruct: true}); err == nil {
		t.Fatal("reconstruction silently invented a clock interval")
	}
	options := ReplayOptions{Since: now, Until: now.Add(time.Second), Reconstruct: true, IncludeRows: true}
	report, err = ReplayRewards(dir, t.TempDir(), options)
	if err != nil || report.InputMode != "reconstructed_30s_receipt_clock" || report.CompleteDecisions != 3 || report.ChangedScores != 1 {
		t.Fatalf("receipt reconstruction: %+v %v", report, err)
	}
	// Moving one required part past the simulated tick must withhold it, even
	// though its source sample timestamp would otherwise be eligible.
	records[len(records)-1].ReceivedAt = now.Add(time.Second)
	dir = writeDecisionArchive(t, records)
	report, err = ReplayRewards(dir, t.TempDir(), options)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range report.Rows {
		if row.Chains[0] == "A" && row.CurrentRecomputed != 0 {
			t.Fatal("future-arriving evidence leaked into a past clock")
		}
	}
}

func TestExitWeightReceiptKeepsRequestHostSeparateFromJudgeHost(t *testing.T) {
	dir := t.TempDir()
	now := time.Now().UTC()
	batches, _ := decisionInputs(t, now)
	advice, snapshot := decisionAdvice(now, batches)
	records := new(decisionHistory).record(advice, snapshot)
	entryID := ""
	for _, r := range records {
		message, err := decisionMessage(r)
		if err != nil {
			t.Fatal(err)
		}
		e, err := Parse(message, now, "test", "")
		if err != nil {
			t.Fatal(err)
		}
		putStoredEvents(t, dir, *e)
		if r.InSnapshot && r.Chains[0] == "A" {
			entryID = r.EntryID
		}
	}
	if entryID == "" {
		t.Fatal("missing existing scored exit")
	}
	raw := map[string]any{"schema_version": 1, "event": "external_reward_selected", "at": now.Add(time.Second), "runtime_id": snapshot.RuntimeID, "configuration_id": snapshot.ConfigurationID, "core_version": snapshot.CoreVersion, "revision": snapshot.Revision, "entry_id": entryID, "source_ip": "192.0.2.99", "destination": "raw.githubusercontent.com", "network": "tcp", "applied": true, "chains": []string{"A", "smart", "github"}}
	data, _ := json.Marshal(raw)
	e, err := Parse(ExternalRewardPrefix+string(data), now.Add(time.Second), "test", "")
	if err != nil {
		t.Fatal(err)
	}
	putStoredEvents(t, dir, *e)
	if err := os.WriteFile(filepath.Join(dir, "services.json"), []byte(`[{"name":"github-raw","domains":["raw.githubusercontent.com"]}]`), 0600); err != nil {
		t.Fatal(err)
	}
	q, err := Query(dir, Filter{Since: now.Add(time.Second), Service: "github-raw", IncludeEvents: true}, now.Add(2*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if len(q.Events) != 1 || q.Events[0].Destination != "raw.githubusercontent.com" || q.Events[0].ExternalReward == nil || q.Events[0].ExternalReward.DecisionEvidence == nil {
		t.Fatal(q.Events)
	}
	proof := q.Events[0].ExternalReward.DecisionEvidence
	if proof.Service != "figma.com" || !reflect.DeepEqual(proof.Hosts, []string{"www.figma.com"}) || proof.SourceIP != "192.0.2.10" {
		t.Fatal("judge evidence was rewritten as the request", proof)
	}
}
