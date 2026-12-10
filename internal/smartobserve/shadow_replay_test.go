package smartobserve

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func writeShadowArchive(t *testing.T, dir string, events ...Event) {
	t.Helper()
	for _, e := range events {
		body, err := json.Marshal(e)
		if err != nil {
			t.Fatal(err)
		}
		prefix := TrafficPrefix
		if e.Revocation != nil {
			prefix = ExternalRewardPrefix
		}
		writeArchive(t, dir, "mihomo-shadow.jsonl", map[string]any{"kind": "log", "received_at": e.ReceivedAt, "message": prefix + string(body)})
	}
}

func writeShadowDemands(t *testing.T, dir string, records ...DeliveryDemand) {
	t.Helper()
	raw, err := json.Marshal(deliveryDemandFile{SchemaVersion: 1, Records: records})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "delivery-demands.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestShadowReplayUsesReceiptClockAndLookbackWithoutWritingInputs(t *testing.T) {
	archive, inputs := t.TempDir(), t.TempDir()
	start := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
	a := shadowTestPart(t, 1, 0, 1, "assets.example", "192.0.2.1", "tcp", []string{"exit", "smart"}, shadowWindowAt(start.Add(-20*time.Second), 1, 20_000_000, 1))
	b := shadowTestPart(t, 2, 0, 2, "assets.example", "192.0.2.1", "tcp", []string{"exit", "smart"}, shadowWindowAt(start.Add(time.Second), 2, 90_000_000, 2))
	c := shadowTestPart(t, 2, 1, 2, "other.example", "192.0.2.2", "tcp", []string{"exit", "smart"}, shadowWindowAt(start.Add(time.Second), 2, 10, 3))
	c.ReceivedAt = start.Add(40 * time.Second)
	future := shadowTestPart(t, 3, 0, 1, "assets.example", "192.0.2.1", "tcp", []string{"exit", "smart"}, shadowWindowAt(start.Add(2*time.Minute), 3, 900_000_000, 4))
	future.ReceivedAt = start.Add(time.Second)
	writeShadowArchive(t, archive, a, b, c, future)
	path := filepath.Join(archive, "mihomo-shadow.jsonl")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	long, err := ReplayQuality(archive, inputs, ShadowReplayOptions{Since: start.Add(-30 * time.Second), Until: start.Add(time.Minute), IncludeFrames: true})
	if err != nil {
		t.Fatal(err)
	}
	short, err := ReplayQuality(archive, inputs, ShadowReplayOptions{Since: start, Until: start.Add(time.Minute), IncludeFrames: true})
	if err != nil {
		t.Fatal(err)
	}
	if short.CandidateWinnerChanges != nil || short.Last.PublishesToSmart || short.Last.Mode != "shadow_only" {
		t.Fatal(short)
	}
	first := shadowRow(t, short.Frames[0], "assets.example").Curves[0].FreshBest
	if first == nil || first.DownloadBytes != 20_000_000 || !first.LookbackOnly {
		t.Fatal("valid prefix evidence lost", first)
	}
	at30 := shadowRow(t, short.Frames[1], "assets.example").Curves[0].FreshBest
	if at30.DownloadBytes != 20_000_000 {
		t.Fatal("incomplete batch or future source window leaked", at30)
	}
	last := shadowRow(t, short.Last, "assets.example").Curves[0].FreshBest
	if last.DownloadBytes != 90_000_000 || !last.ReceivedAt.Equal(c.ReceivedAt) {
		t.Fatal("batch availability time wrong", last)
	}
	other := shadowRow(t, long.Last, "assets.example").Curves[0].FreshBest
	if last.ID != other.ID || last.FreshMBPerSecond != other.FreshMBPerSecond {
		t.Fatal("replay starting point changed current evidence")
	}
	after, _ := os.ReadFile(path)
	if !reflect.DeepEqual(before, after) {
		t.Fatal("replay mutated archive")
	}
	files, _ := os.ReadDir(inputs)
	if len(files) != 0 {
		t.Fatal("replay created state, policy or database")
	}
}

func TestShadowReplayAndQueryExcludeReceiptsExactlyAtUntil(t *testing.T) {
	archive, inputs, storeDir := t.TempDir(), t.TempDir(), t.TempDir()
	until := time.Date(2026, 12, 10, 8, 1, 0, 0, time.UTC)
	e := shadowTestPart(t, 1, 0, 1, "assets.example", "192.0.2.1", "tcp", []string{"exit", "smart"}, shadowWindowAt(until.Add(-time.Second), 1, 1000, 1))
	e.ReceivedAt = until
	writeShadowArchive(t, archive, e)
	demand := shadowDemand("at-end", until.Add(-10*time.Second))
	demand.ReceivedAt = until
	writeShadowDemands(t, inputs, demand)
	r, err := ReplayQuality(archive, inputs, ShadowReplayOptions{Since: until.Add(-time.Minute), Until: until, IncludeFrames: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Last.Delivery) != 0 || len(r.Last.Tasks) != 0 {
		t.Fatal("exclusive end receipt included", r.Last)
	}
	if err := withStore(storeDir, true, func(s *store) error { _, err := s.append([]Event{e}, nil); return err }); err != nil {
		t.Fatal(err)
	}
	writeShadowDemands(t, storeDir, demand)
	q, err := Query(storeDir, Filter{Since: until.Add(-time.Minute), Until: until}, until.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(q.ShadowQuality.Delivery) != 0 || len(q.ShadowQuality.Tasks) != 0 || !q.ShadowQuality.AsOf.Equal(until) {
		t.Fatal("query historical receipt cut disagreed", q.ShadowQuality)
	}
}

func TestShadowReplayPreservesExpiredHistoryLikeQuery(t *testing.T) {
	archive, inputs, storeDir := t.TempDir(), t.TempDir(), t.TempDir()
	start := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
	until := start.Add(10 * time.Minute)
	chain := []string{"exit", "smart"}
	bulk := shadowTestPart(t, 1, 0, 1, "assets.example", "192.0.2.1", "tcp", chain, shadowWindowAt(start.Add(time.Second), 1, 20_000_000, 1))
	ended := shadowTestPart(t, 2, 0, 1, "ended.example", "192.0.2.2", "tcp", chain, shadowWindowAt(start.Add(2*time.Second), 2, 30_000_000, 2))
	recent := shadowTestPart(t, 3, 0, 1, "assets.example", "192.0.2.1", "tcp", chain, shadowWindowAt(start.Add(7*time.Minute), 420, 7_225, 3))
	events := []Event{bulk, ended, recent}
	writeShadowArchive(t, archive, events...)
	if err := withStore(storeDir, true, func(s *store) error { _, err := s.append(events, nil); return err }); err != nil {
		t.Fatal(err)
	}
	replay, err := ReplayQuality(archive, inputs, ShadowReplayOptions{Since: start, Until: until, IncludeFrames: true})
	if err != nil {
		t.Fatal(err)
	}
	query, err := Query(storeDir, Filter{Since: start, Until: until}, until.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(replay.Last.Delivery, query.ShadowQuality.Delivery) {
		t.Fatalf("replay discarded report history: replay=%+v query=%+v", replay.Last.Delivery, query.ShadowQuality.Delivery)
	}
	curve := shadowRow(t, replay.Last, "assets.example").Curves[0]
	if curve.HistoricalBest == nil || curve.HistoricalBest.DownloadBytes != 20_000_000 || curve.HistoricalBest.FreshEligible || curve.FreshBest == nil || curve.FreshBest.DownloadBytes != 7_225 {
		t.Fatal("old bulk must remain historical without renewing its freshness", curve)
	}
	endedCurve := shadowRow(t, replay.Last, "ended.example").Curves[0]
	if endedCurve.HistoricalBest == nil || endedCurve.HistoricalBest.DownloadBytes != 30_000_000 || endedCurve.FreshBest != nil {
		t.Fatal("an expired scope must retain history without a fresh demonstration", endedCurve)
	}
}

func TestShadowReplayAndQueryShareSourceLookbackForWholeBatches(t *testing.T) {
	archive, inputs, storeDir := t.TempDir(), t.TempDir(), t.TempDir()
	start := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
	until := start.Add(time.Minute)
	lookback := shadowLookback(start)
	chain := []string{"exit", "smart"}
	old := shadowTestPart(t, 1, 0, 1, "too-old.example", "192.0.2.1", "tcp", chain, shadowWindowAt(lookback.Add(-time.Minute), 1, 100_000_000, 1))
	old.ReceivedAt = start.Add(time.Second)
	early := shadowTestPart(t, 2, 0, 2, "assets.example", "192.0.2.2", "tcp", chain, shadowWindowAt(lookback.Add(-2*time.Second), 2, 20_000_000, 2))
	early.ReceivedAt = lookback.Add(-time.Second)
	late := shadowTestPart(t, 2, 1, 2, "assets.example", "192.0.2.2", "tcp", chain, shadowWindowAt(lookback.Add(time.Second), 5, 10_000_000, 3))
	late.ReceivedAt = start.Add(2 * time.Second)
	writeShadowArchive(t, archive, old, early, late)
	if _, err := Collect(storeDir, archive, until); err != nil {
		t.Fatal(err)
	}
	replay, err := ReplayQuality(archive, inputs, ShadowReplayOptions{Since: start, Until: until, IncludeFrames: true})
	if err != nil {
		t.Fatal(err)
	}
	query, err := Query(storeDir, Filter{Since: start, Until: until}, until.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(replay.Last.Delivery, query.ShadowQuality.Delivery) || len(replay.Last.Delivery) != 1 || len(replay.Last.TrafficGaps) != 0 {
		t.Fatalf("source membership or full batch differs: replay=%+v query=%+v", replay.Last, query.ShadowQuality)
	}
	if len(replay.Frames[0].Delivery) != 0 || len(replay.Frames[0].TrafficGaps) != 0 {
		t.Fatal("a later part made its out-of-range earlier part visible prematurely", replay.Frames[0])
	}
	proof := replay.Last.Delivery[0].Curves[0].HistoricalBest
	if proof == nil || proof.DownloadBytes != 20_000_000 || !proof.ReceivedAt.Equal(late.ReceivedAt) {
		t.Fatal("early part lost or availability moved before the final part", proof)
	}
}

func TestShadowReplayAndQueryShareHalfOpenGapRange(t *testing.T) {
	archive, inputs, storeDir := t.TempDir(), t.TempDir(), t.TempDir()
	start := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
	until := start.Add(time.Minute)
	lookback := shadowLookback(start)
	for i, at := range []time.Time{lookback.Add(-time.Nanosecond), lookback, start.Add(time.Second), until} {
		writeArchive(t, archive, "mihomo-shadow.jsonl", map[string]any{"kind": "gap", "received_at": at, "reason": "source_gap", "count": i + 1})
	}
	if _, err := Collect(storeDir, archive, until); err != nil {
		t.Fatal(err)
	}
	replay, err := ReplayQuality(archive, inputs, ShadowReplayOptions{Since: start, Until: until})
	if err != nil {
		t.Fatal(err)
	}
	query, err := Query(storeDir, Filter{Since: start, Until: until}, until.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(replay.Last.ArchiveGaps, query.ShadowQuality.ArchiveGaps) || len(replay.Last.ArchiveGaps) != 2 {
		t.Fatalf("gap range differs: replay=%+v query=%+v", replay.Last.ArchiveGaps, query.ShadowQuality.ArchiveGaps)
	}
	if replay.ArchiveGaps != 1 || replay.Last.ArchiveGaps[0].ID == "" || replay.Last.ArchiveGaps[0].Reason != "source_gap; count=2" || replay.Last.ArchiveGaps[1].Reason != "source_gap; count=3" {
		t.Fatal("gap evidence count or identity lost", replay.Last.ArchiveGaps)
	}
}

func TestShadowDemandInputValidationCannotFabricateTargetProgress(t *testing.T) {
	deadline := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name  string
		alter func(*DeliveryDemand)
	}{
		{"negative_content", func(d *DeliveryDemand) { d.ContentBytesByDeadline = shadowInt(-1) }},
		{"future_deadline_progress", func(d *DeliveryDemand) { d.ObservedAt = d.Deadline.Add(-time.Second) }},
		{"early_success_conflicts_with_deadline", func(d *DeliveryDemand) {
			at := d.Deadline.Add(-time.Second)
			d.CompletedAt = &at
			d.FinalContentBytes = shadowInt(100)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			d := shadowDemand("task", deadline)
			tc.alter(&d)
			writeShadowDemands(t, dir, d)
			if _, err := loadShadowInputs(dir); err == nil {
				t.Fatal("contradictory evidence accepted")
			}
		})
	}
}
