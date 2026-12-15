package smartobserve

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"localclash/internal/logarchive"
	"localclash/internal/smartexternal"
)

type selectionTestReceipt struct {
	Event
	ExternalRewardObservation
}

func selectionTestReceiptAt(at time.Time, host string, comparison *smartexternal.SelectionComparison) selectionTestReceipt {
	return selectionTestReceipt{
		Event: Event{SchemaVersion: 1, Event: "external_reward_selected", At: at, ReceivedAt: at, CoreVersion: "test-core",
			RuntimeID: "runtime", ConfigurationID: "configuration", SourceIP: "192.0.2.1", Destination: host, Network: "tcp"},
		ExternalRewardObservation: ExternalRewardObservation{Revision: 1, EntryID: "exit", WinnerRecheck: "relative_advantage",
			Applied: true, EffectivePoints: .1, Chains: []string{"exit", "smart"}, SelectionComparison: comparison},
	}
}

func selectionTestRecord(t *testing.T, e any, prefix string, at time.Time) logarchive.Record {
	t.Helper()
	data, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	return logarchive.Record{Kind: "log", Message: prefix + string(data), ReceivedAt: at}
}

func TestReplaySelectionOutcomesUseFullScopeAndDoNotReuseWindows(t *testing.T) {
	start := time.Date(2026, 12, 12, 13, 0, 0, 0, time.UTC)
	end := start.Add(70 * time.Second)
	host, source := "artifact.example", "192.0.2.1"
	chain := []string{"exit", "smart"}
	first := selectionTestReceiptAt(start.Add(500*time.Millisecond), host, &smartexternal.SelectionComparison{RankChanged: true})
	// The sample and receipt write the same address with different IP forms.
	first.SourceIP = "::ffff:192.0.2.1"
	second := selectionTestReceiptAt(start.Add(3500*time.Millisecond), host, &smartexternal.SelectionComparison{})
	trial := selectionTestReceiptAt(start.Add(1500*time.Millisecond), host, &smartexternal.SelectionComparison{Trial: true, RankChanged: true})
	fallback := selectionTestReceiptAt(start.Add(1800*time.Millisecond), host, nil)
	fallback.Applied, fallback.WinnerRecheck = false, "preferred_dial_fallback"
	observed := selectionTestReceiptAt(start.Add(1900*time.Millisecond), host, nil)
	observed.Applied, observed.Event.Event = false, "external_reward_observed"
	var windows []TrafficWindow
	for i, download := range []int64{5_000, 120, 0, 50_000, 0} {
		w := shadowWindowAt(start.Add(time.Duration(i+1)*time.Second), uint64(i+1), download, 1)
		w.Upload = int64(i)
		windows = append(windows, w)
	}
	matching := shadowTestPart(t, 1, 0, 2, host, source, "tcp", chain, windows...)
	// Both parts are required, even though this live flow uses an older configuration.
	otherConfig := shadowTestPart(t, 1, 1, 2, host, source, "tcp", chain,
		shadowWindowAt(start.Add(5*time.Second), 5, 90_000, 2))
	otherConfig.Traffic.ConfigurationID = "earlier-configuration"
	later := shadowTestPart(t, 2, 0, 1, host, source, "tcp", chain,
		shadowWindowAt(start.Add(36*time.Second), 36, 240, 2))
	traffic := []Event{matching, otherConfig, later}
	for i, mutate := range []func(*Event){
		func(e *Event) { e.SourceIP = "192.0.2.2" },
		func(e *Event) { e.Destination = "unrelated.artifact.example" },
		func(e *Event) { e.Network = "udp" },
		func(e *Event) { e.Traffic.Chains = []string{"smart", "exit"} },
		func(e *Event) { e.Traffic.RuntimeID = "other-runtime" },
		func(e *Event) { e.CoreVersion = "other-core" },
	} {
		nonmatching := shadowTestPart(t, uint64(3+i), 0, 1, host, source, "tcp", chain,
			shadowWindowAt(start.Add(2*time.Second), 2, 99_999, 1))
		mutate(&nonmatching)
		traffic = append(traffic, nonmatching)
	}
	var records []logarchive.Record
	for _, e := range traffic {
		records = append(records, selectionTestRecord(t, e, TrafficPrefix, e.ReceivedAt))
	}
	// Identical copies with later archive receipts contribute once.
	duplicatePart := matching
	duplicatePart.ReceivedAt = duplicatePart.ReceivedAt.Add(time.Second)
	traffic = append(traffic, duplicatePart)
	records = append(records, selectionTestRecord(t, matching, TrafficPrefix, duplicatePart.ReceivedAt))
	for _, s := range []selectionTestReceipt{second, trial, fallback, observed, first, first} {
		records = append(records, selectionTestRecord(t, s, ExternalRewardPrefix, s.At))
	}
	records = append(records, logarchive.Record{Kind: "log", ReceivedAt: end})
	dir := writeDecisionArchive(t, records)
	options := ReplayOptions{Since: start, Until: end, IncludeRows: true}
	got, err := ReplayRewards(dir, "", options)
	if err != nil {
		t.Fatal(err)
	}
	r := got.SelectionOutcomes
	g := got.SelectionGroups
	if g == nil || g.All.ByRequest.Groups != 1 || g.All.ByRequest.Largest != 2 ||
		g.All.ByProof.Unmatched != 2 || g.RankChanged.ByRequest.Groups != 1 ||
		*g.All.ByRequest.Horizons[0].DownloadBytes != 120 || *g.All.ByRequest.Horizons[1].DownloadBytes != 360 {
		t.Fatalf("grouping reused intervals or treated old receipts as proof: %+v", g)
	}
	if r.AppliedReceipts != 2 || r.DuplicateReceipts != 1 || r.IncompleteBatches != 0 || len(r.Rows) != 2 {
		t.Fatalf("wrong applied receipt or batch count: %+v", r)
	}
	for _, horizon := range r.Horizons {
		changed := horizon.RankChanged
		if changed.Receipts != 1 || changed.Positive != 1 || changed.Superseded != 1 || changed.WindowCount != 2 ||
			changed.DownloadBytes == nil || *changed.DownloadBytes != 120 || changed.UploadBytes == nil || *changed.UploadBytes != 3 {
			t.Fatalf("lost full windows or admitted a crossing/unrelated window: %+v", changed)
		}
	}
	short, long := r.Horizons[0].RankUnchanged, r.Horizons[1].RankUnchanged
	if short.Zero != 1 || short.Unknown != 0 || short.WindowCount != 1 || short.DownloadBytes == nil || *short.DownloadBytes != 0 ||
		long.Positive != 1 || long.WindowCount != 2 || long.DownloadBytes == nil || *long.DownloadBytes != 240 {
		t.Fatalf("followup range or observed zero incorrect: short %+v long %+v", short, long)
	}
	if got.RequestImpact == nil || got.RequestImpact.Selections != r.AppliedReceipts || got.CandidateWinnerChanges != nil {
		t.Fatalf("wrong policy replay cohort or inferred winner: %+v", got)
	}
	quality, err := ReplayQuality(dir, t.TempDir(), ShadowReplayOptions{Since: start, Until: end, IncludeFrames: true,
		Filter: Filter{SourceIP: "192.0.2.200"}})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(quality.RecordedReference.SelectionOutcomes, r) {
		t.Fatalf("shadow replay lost or rescoped recorded outcomes: %+v", quality.RecordedReference.SelectionOutcomes)
	}
}

func TestReplaySelectionOutcomesUnknownWhenTrafficEvidenceIsMissing(t *testing.T) {
	start := time.Date(2026, 12, 12, 14, 0, 0, 0, time.UTC)
	end := start.Add(8 * time.Second)
	changed := &smartexternal.SelectionComparison{RankChanged: true}
	var records []logarchive.Record
	for _, host := range []string{"partial.example", "conflict.example", "overlap.example", "gap.example", "old.example", "unknown-scope.example", "out-of-range.example"} {
		r := selectionTestReceiptAt(start, host, changed)
		switch host {
		case "old.example":
			r.SelectionComparison = nil
		case "unknown-scope.example":
			r.SourceIP = ""
		case "out-of-range.example":
			r.At = end
		}
		records = append(records, selectionTestRecord(t, r, ExternalRewardPrefix, r.At))
	}
	part := func(batch, count uint64, host string, w TrafficWindow) Event {
		return shadowTestPart(t, batch, 0, count, host, "192.0.2.1", "tcp", []string{"exit", "smart"}, w)
	}
	partial := part(1, 2, "partial.example", shadowWindowAt(start.Add(time.Second), 1, 99_999, 1))
	conflictA := part(2, 1, "conflict.example", shadowWindowAt(start.Add(time.Second), 1, 12, 1))
	conflictB := part(2, 1, "conflict.example", shadowWindowAt(start.Add(time.Second), 1, 13, 1))
	overlapA := part(3, 1, "overlap.example", shadowWindowAt(start.Add(time.Second), 1, 100, 1))
	overlapB := part(4, 1, "overlap.example", shadowWindowAt(start.Add(1500*time.Millisecond), 2, 200, 1))
	gap := part(5, 1, "gap.example", shadowWindowAt(start.Add(3*time.Second), 3, 800, 1))
	short := shadowWindowAt(start.Add(5*time.Second), 5, 65_536, 1)
	short.Start, short.Duration = short.At.Add(-100*time.Millisecond), "100ms"
	shortPart := part(6, 1, "gap.example", short)
	zero := part(7, 1, "old.example", shadowWindowAt(start.Add(7*time.Second), 7, 0, 1))
	late := part(8, 1, "old.example", shadowWindowAt(start.Add(8*time.Second), 8, 1024, 1))
	late.ReceivedAt = end
	for _, e := range []Event{partial, conflictA, conflictB, overlapA, overlapB, gap, shortPart, zero, late} {
		records = append(records, selectionTestRecord(t, e, TrafficPrefix, e.ReceivedAt))
	}
	records = append(records, logarchive.Record{Kind: "gap", ReceivedAt: start.Add(2500 * time.Millisecond), Reason: "source_disconnected"})
	records = append(records, logarchive.Record{Kind: "log", ReceivedAt: start.Add(3500 * time.Millisecond), Message: TrafficPrefix + "{}"})
	report, err := ReplayRewards(writeDecisionArchive(t, records), "", ReplayOptions{Since: start, Until: end, IncludeRows: true})
	if err != nil {
		t.Fatal(err)
	}
	r := report.SelectionOutcomes
	if r.AppliedReceipts != 6 || r.ReceiptsWithoutScope != 1 || r.IncompleteBatches != 2 || r.UnreadableParts != 1 {
		t.Fatalf("archive coverage or boundaries lost: %+v", r)
	}
	for _, h := range r.Horizons {
		if h.RankChanged.Unknown != 5 || h.RankChanged.DownloadBytes != nil || h.RankChanged.EndTruncated != 5 ||
			h.RankUnknown.Zero != 1 || h.RankUnknown.WindowCount != 1 || h.RankUnknown.DownloadBytes == nil || *h.RankUnknown.DownloadBytes != 0 {
			t.Fatalf("missing evidence turned into bytes or a legacy rank: %+v", h)
		}
	}
	for _, row := range r.Rows {
		if row.Destination == "gap.example" && (!row.Horizons[0].ArchiveGap || row.Horizons[0].DownloadBytes != nil) {
			t.Fatalf("archive gap crossed or unreported: %+v", row)
		}
	}
}
