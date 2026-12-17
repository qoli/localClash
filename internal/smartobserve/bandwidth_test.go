package smartobserve

import (
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"
)

func throughputPayload(t *testing.T, kind, network string, at time.Time) string {
	t.Helper()
	upload, download, peak, rate := int64(128), int64(30000), int64(12000), float64(10000)
	start := at.Add(-3 * time.Second)
	e := Event{SchemaVersion: 1, Event: kind, At: at, CoreVersion: "smart-throughput", Group: "download", Node: "exit", FlowID: "flow", Target: "GeoSite [youtube]", Destination: "*.googlevideo.com", Network: network,
		UploadedBytes: &upload, DownloadedBytes: &download, Duration: "3s", Reason: "sustained-low-throughput",
		Bandwidth: &Bandwidth{RateBasis: "window_average", WindowStart: &start, DownloadBytesPerSec: &rate, PeakBytesPerSec: &peak}}
	if kind == "throughput_summary" {
		e.Bandwidth.RateBasis = "connection_lifetime"
	}
	b, err := json.Marshal(struct {
		Event
		At string `json:"at"`
	}{e, at.Format("2006-01-02T15:04:05.000000000Z07:00")})
	if err != nil {
		t.Fatal(err)
	}
	return ThroughputPrefix + string(b)
}

// Optional integration input comes from the maintained Smart producer's real
// CONNECT payload test. It must be explicitly supplied, never a saved fallback.
func TestThroughputMaintainedProducerFixture(t *testing.T) {
	path := os.Getenv("MIHOMO_THROUGHPUT_FIXTURE")
	if path == "" {
		t.Skip("explicit maintained producer fixture not supplied")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var raw []json.RawMessage
	if err = json.Unmarshal(data, &raw); err != nil {
		t.Fatal(err)
	}
	if len(raw) != 9 {
		t.Fatalf("producer events=%d, want 9", len(raw))
	}
	dir := t.TempDir()
	for _, wire := range raw {
		e, err := Parse(ThroughputPrefix+string(wire), time.Now(), "maintained-producer", "")
		if err != nil || e == nil {
			t.Fatalf("wire=%s err=%v", wire, err)
		}
		if err = withStore(dir, true, func(s *store) error { _, err := s.append([]Event{*e}, nil); return err }); err != nil {
			t.Fatal(err)
		}
	}
	r, err := Query(dir, Filter{IncludeEvents: true}, time.Now())
	if err != nil || len(r.Events) != 9 {
		t.Fatalf("query=%+v %v", r, err)
	}
	var signals, summaries uint64
	for _, row := range r.Rows {
		if row.ObservedSentFlows != nil || row.AttemptTotal != nil {
			t.Fatal("bandwidth invented UDP counts")
		}
		signals += row.Bandwidth.SignalEvents
		summaries += row.Bandwidth.ClosedFlowSummaries
	}
	if signals != 6 || summaries != 3 {
		t.Fatalf("signals=%d summaries=%d", signals, summaries)
	}
}

func TestBandwidthSummaryIndependentOfShardOrder(t *testing.T) {
	at := time.Now().UTC()
	early, same, latest := 1.0, 2.0, 3.0
	n := int64(17)
	events := []Event{
		{ID: "b", Event: "throughput_signal", At: at, Bandwidth: &Bandwidth{RateBasis: "latest", DownloadBytesPerSec: &latest}},
		{ID: "c", Event: "throughput_summary", At: at.Add(time.Second), DownloadedBytes: &n, Bandwidth: &Bandwidth{}},
		{ID: "a", Event: "throughput_window", At: at, Bandwidth: &Bandwidth{RateBasis: "same", DownloadBytesPerSec: &same}},
		{ID: "z", Event: "throughput_summary", At: at.Add(-time.Second), DownloadedBytes: &n, Bandwidth: &Bandwidth{RateBasis: "early", DownloadBytesPerSec: &early}},
		{ID: "y", Event: "throughput_legacy_low", At: at.Add(-2 * time.Second), Bandwidth: &Bandwidth{}},
	}
	for first := range events {
		var b BandwidthSummary
		for j := range events {
			b.observe(events[(j+first)%len(events)])
		}
		if !b.LastSignalAt.Equal(at) || !b.LastSummaryAt.Equal(at.Add(time.Second)) ||
			b.LastRateBasis != "latest" || *b.LastDownloadRate != latest || b.CompletedDownloadBytes != 34 ||
			b.SignalEvents != 1 || b.LegacyLowEvents != 1 || b.WindowEvents != 1 || b.ClosedFlowSummaries != 2 {
			t.Fatalf("first=%d %+v", first, b)
		}
	}
}

func TestThroughputRecurringSignalsAndSummaryPersistSeparately(t *testing.T) {
	archive, dir := t.TempDir(), t.TempDir()
	at := timestamp(t, "2026-12-05T12:45:56.563904830+08:00")
	var records []map[string]any
	for i, kind := range []string{"throughput_signal", "throughput_signal", "throughput_window", "throughput_summary"} {
		records = append(records, map[string]any{"received_at": at.Add(time.Minute), "kind": "log", "message": throughputPayload(t, kind, "tcp", at.Add(time.Duration(i)*time.Second))})
	}
	writeArchive(t, archive, "mihomo-bandwidth.jsonl", records...)
	n, err := Collect(dir, archive, at.Add(time.Minute))
	if err != nil || n != 4 {
		t.Fatalf("collect=%d %v", n, err)
	}
	n, err = Collect(dir, archive, at.Add(2*time.Minute))
	if err != nil || n != 0 {
		t.Fatalf("repeat=%d %v", n, err)
	}
	r, err := Query(dir, Filter{IncludeEvents: true, Network: "tcp"}, at.Add(time.Hour))
	if err != nil || len(r.Rows) != 1 || len(r.Events) != 4 {
		t.Fatalf("query=%+v %v", r, err)
	}
	b := r.Rows[0].Bandwidth
	if b.SignalEvents != 2 || b.WindowEvents != 1 || b.ClosedFlowSummaries != 1 || b.CompletedDownloadBytes != 30000 || *b.LastDownloadRate != 10000 || r.Rows[0].ObservedAssociations != nil || r.Rows[0].AttemptTotal != nil {
		t.Fatalf("summary=%+v", r.Rows[0])
	}
	if r.Events[0].OriginalAt != "2026-12-05T12:45:56.563904830+08:00" {
		t.Fatalf("precision lost: %+v", r.Events[0])
	}
}

func TestLegacyThroughputDoesNotInventNetworkOrCountPhasesAsFlows(t *testing.T) {
	at := timestamp(t, "2026-12-05T12:27:27+08:00")
	lines := []string{
		`[SmartMonitor] Observed low throughput: group=[ChatGPT 台灣優先] node=[[02] 🇹🇼 台湾05 [Statsig TW]] wildcard=[*.chatgpt.com] duration=[11.000014584s] upload=[212] download=[29367] observation=[100]`,
		`[SmartMonitor] Throughput evidence: group=[ChatGPT 台灣優先] node=[[02] 🇹🇼 台湾05 [Statsig TW]] wildcard=[*.chatgpt.com] reason=[sustained-low-throughput] reference-bytes-per-second=[0] observed-bytes-per-second=[0]`,
		`[SmartMonitor] Suspect active connection: group=[ChatGPT 台灣優先] node=[[02] 🇹🇼 台湾05 [Statsig TW]] wildcard=[*.chatgpt.com] reason=[sustained-low-throughput] duration=[3s] upload=[128] download=[24000] observation=[1]`,
	}
	dir := t.TempDir()
	for _, line := range lines {
		e, err := Parse(line, at, "legacy", "")
		if err != nil || e == nil {
			t.Fatalf("parse=%+v %v", e, err)
		}
		if e.Network != "" || e.FlowID != "" || e.TimeBasis != "received" || e.Node != "[02] 🇹🇼 台湾05 [Statsig TW]" {
			t.Fatalf("invented identity: %+v", e)
		}
		if e.Event == "throughput_legacy_evidence" && (e.Bandwidth.DownloadBytesPerSec != nil || e.Bandwidth.ReferenceBytesPerSec != nil) {
			t.Fatal("unavailable legacy rate became zero measurement")
		}
		if err := withStore(dir, true, func(s *store) error { _, err := s.append([]Event{*e}, nil); return err }); err != nil {
			t.Fatal(err)
		}
	}
	r, err := Query(dir, Filter{}, at)
	if err != nil || len(r.Rows) != 1 {
		t.Fatalf("query=%+v %v", r, err)
	}
	b := r.Rows[0].Bandwidth
	if b.LegacyLowEvents != 1 || b.LegacyEvidenceEvents != 1 || b.LegacySuspectEvents != 1 || b.SignalEvents != 0 || b.ClosedFlowSummaries != 0 || r.Rows[0].ObservedSentFlows != nil {
		t.Fatalf("counts=%+v", r.Rows[0])
	}
}

func TestStructuredThroughputInvalidMeasurementsFailExplicitly(t *testing.T) {
	at := timestamp(t, "2026-12-05T12:45:56+08:00")
	for _, network := range []string{"tcp", "udp"} {
		line := throughputPayload(t, "throughput_signal", network, at)
		e, err := Parse(line, at, "test", "")
		if err != nil || e.Network != network {
			t.Fatalf("%s: %+v %v", network, e, err)
		}
	}
	var e Event
	_ = json.Unmarshal([]byte(throughputPayload(t, "throughput_signal", "tcp", at)[len(ThroughputPrefix):]), &e)
	for _, change := range []func(*Event){func(e *Event) { e.Network = "" }, func(e *Event) { e.Bandwidth = nil }, func(e *Event) { e.Duration = "0s" }, func(e *Event) { e.Bandwidth.WindowStart = nil }, func(e *Event) { v := int64(-1); e.DownloadedBytes = &v }} {
		copyJSON, _ := json.Marshal(e)
		var invalid Event
		_ = json.Unmarshal(copyJSON, &invalid)
		change(&invalid)
		b, _ := json.Marshal(invalid)
		if _, err := Parse(ThroughputPrefix+string(b), at, "test", ""); err == nil {
			t.Fatal(fmt.Sprintf("accepted invalid %s", b))
		}
	}
}

func TestThroughputClockCorrectionPreservesMeasuredDurationAndRate(t *testing.T) {
	at := timestamp(t, "2026-12-05T12:45:56+08:00")
	var e Event
	_ = json.Unmarshal([]byte(throughputPayload(t, "throughput_window", "tcp", at)[len(ThroughputPrefix):]), &e)
	// Wall time moved backwards during a real three-second monotonic window.
	start := at.Add(time.Second)
	e.Bandwidth.WindowStart = &start
	wire, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := Parse(ThroughputPrefix+string(wire), at, "clock-adjusted", "")
	if err != nil || parsed.Duration != "3s" || *parsed.Bandwidth.DownloadBytesPerSec != 10000 || !parsed.Bandwidth.WindowStart.Equal(start) {
		t.Fatalf("clock correction lost measurement: %+v %v", parsed, err)
	}
}
