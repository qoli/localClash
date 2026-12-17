package smartobserve

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func trafficPart(t *testing.T, runtime string, batch, index, count uint64, source, host, network string, windows ...TrafficWindow) string {
	t.Helper()
	at := timestamp(t, "2026-12-05T16:39:30.123456789+08:00").Add(time.Duration(batch-1) * 30 * time.Second)
	e := Event{SchemaVersion: 1, Event: "traffic_sample", At: at, CoreVersion: "test-core", SourceIP: source, Destination: host, Network: network,
		Traffic: &TrafficSample{RuntimeID: runtime, BatchSequence: batch, PartIndex: index, PartCount: count, Chains: []string{"exit-" + network, "smart"}, Windows: windows}}
	if e.Traffic.Windows == nil {
		e.Traffic.Windows = []TrafficWindow{}
	}
	data, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	return TrafficPrefix + string(data)
}

func trafficWindow(t *testing.T, seq uint64, up, down int64) TrafficWindow {
	start := timestamp(t, "2026-12-05T16:39:00.123456789+08:00").Add(time.Duration(seq-1) * time.Second)
	return TrafficWindow{Sequence: seq, Start: start, At: start.Add(time.Second), Duration: "1s", Upload: up, Download: down, Connections: 1}
}

func appendTraffic(t *testing.T, dir string, messages ...string) {
	t.Helper()
	var events []Event
	for _, msg := range messages {
		e, err := Parse(msg, time.Now(), "test", "")
		if err != nil || e == nil {
			t.Fatalf("parse: %v", err)
		}
		events = append(events, *e)
	}
	if err := withStore(dir, true, func(s *store) error { _, err := s.append(events, nil); return err }); err != nil {
		t.Fatal(err)
	}
}

func TestTrafficAggregateConcurrentPeaksAndQuietWindows(t *testing.T) {
	dir, archive := t.TempDir(), t.TempDir()
	// Host peaks occur in different seconds. Their maxima must not be added.
	// The first second does reach 20 MB/s, across two hosts and protocols.
	a := trafficPart(t, "runtime", 1, 0, 3, "192.0.2.10", "www.figma.com", "tcp", trafficWindow(t, 1, 1, 8_000_000), trafficWindow(t, 2, 1, 10_000_000), trafficWindow(t, 3, 1, 0), trafficWindow(t, 4, 0, 0))
	b := trafficPart(t, "runtime", 1, 1, 3, "192.0.2.10", "static.figma.com", "udp", trafficWindow(t, 1, 1, 12_000_000), trafficWindow(t, 2, 1, 0), trafficWindow(t, 3, 1, 0), trafficWindow(t, 4, 0, 0))
	c := trafficPart(t, "runtime", 1, 2, 3, "192.0.2.11", "static.figma.com", "tcp", trafficWindow(t, 1, 1, 50_000_000))
	for _, msg := range []string{a, b, c} {
		writeArchive(t, archive, "mihomo-traffic.jsonl", map[string]any{"kind": "log", "received_at": time.Now(), "message": msg})
	}
	if n, err := Collect(dir, archive, time.Now()); err != nil || n != 3 {
		t.Fatalf("collect=%d %v", n, err)
	}
	if n, err := Collect(dir, archive, time.Now()); err != nil || n != 0 {
		t.Fatalf("replay=%d %v", n, err)
	}
	r, err := Query(dir, Filter{SourceIP: "192.0.2.10", Service: "figma.com", IncludeEvents: true}, time.Now())
	if err != nil || len(r.ServiceBandwidth) != 1 {
		t.Fatalf("query=%+v %v", r, err)
	}
	v := r.ServiceBandwidth[0]
	if v.PeakDownloadRate != 20_000_000 || v.Download != 30_000_000 || v.NoDownloadDuration != "2s" || v.LongestNoDownloadDuration != "2s" || len(v.Windows) != 4 || v.Windows[0].Connections != 2 || len(v.Windows[0].Routes) != 2 {
		t.Fatalf("aggregate=%+v", v)
	}
	if len(r.Rows) != 0 || r.CoverageComplete {
		t.Fatal("traffic became lifecycle counts or complete global coverage")
	}
	// A batch reported 26 seconds later must still be selectable by sample time.
	r, err = Query(dir, Filter{Since: trafficWindow(t, 2, 0, 0).At, Until: trafficWindow(t, 3, 0, 0).At, SourceIP: "192.0.2.10"}, time.Now())
	if err != nil || len(r.ServiceBandwidth) != 1 || r.ServiceBandwidth[0].SampleWindows != 1 || r.ServiceBandwidth[0].PeakDownloadRate != 10_000_000 {
		t.Fatalf("sample-time query=%+v %v", r, err)
	}
}

func TestTrafficDetailShardsUseSourcePartOrder(t *testing.T) {
	dir := t.TempDir()
	now := timestamp(t, "2026-12-05T16:40:00+08:00")
	if err := PrepareStorage(dir, now); err != nil {
		t.Fatal(err)
	}
	for i, host := range []string{"b.example.org", "a.example.org"} {
		appendTraffic(t, dir, trafficPart(t, "runtime", 1, uint64(i), 2, "192.0.2.10", host, "tcp", trafficWindow(t, 1, 0, 10)))
	}
	policy, err := rewardPolicy(0)
	if err != nil {
		t.Fatal(err)
	}
	if err := withStore(dir, false, func(s *store) error {
		if len(s.children) != 2 {
			t.Fatal("expected two independent detail segments")
		}
		for i := 0; i < 2; i++ {
			r := Result{RewardPolicy: policy}
			if err := queryServiceTraffic(s, dir, Filter{IncludeEvents: true}, now, &r); err != nil {
				return err
			}
			if len(r.TrafficGaps) != 0 || len(r.ServiceBandwidth) != 1 || len(r.ServiceBandwidth[0].Windows) != 1 {
				t.Fatal("split batch was not reassembled", r)
			}
			w := r.ServiceBandwidth[0].Windows[0]
			if w.Download != 20 || len(w.Routes) != 2 || w.Routes[0].Host != "b.example.org" || w.Routes[1].Host != "a.example.org" {
				t.Fatalf("order=%d routes=%+v", i, w.Routes)
			}
			s.children[0], s.children[1] = s.children[1], s.children[0]
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestTrafficMissingPartAndBatchNeverInventQuietOrPeak(t *testing.T) {
	dir := t.TempDir()
	appendTraffic(t, dir, trafficPart(t, "r", 1, 0, 1, "192.0.2.10", "www.figma.com", "tcp", trafficWindow(t, 1, 0, 0)))
	// The missing second part might contain received data. Do not call it quiet.
	appendTraffic(t, dir, trafficPart(t, "r", 2, 0, 2, "192.0.2.10", "www.figma.com", "tcp", trafficWindow(t, 31, 0, 0)))
	appendTraffic(t, dir, trafficPart(t, "r", 4, 0, 1, "192.0.2.10", "www.figma.com", "tcp", trafficWindow(t, 91, 0, 0)))
	r, err := Query(dir, Filter{}, time.Now())
	if err != nil || len(r.TrafficGaps) != 2 || len(r.ServiceBandwidth) != 1 {
		t.Fatalf("gaps=%+v %v", r, err)
	}
	v := r.ServiceBandwidth[0]
	if v.SampleWindows != 2 || v.NoDownloadDuration != "2s" || v.LongestNoDownloadDuration != "1s" {
		t.Fatalf("invented continuity=%+v", v)
	}
	filtered, err := Query(dir, Filter{SourceIP: "192.0.2.99", IncludeEvents: true}, time.Now())
	if err != nil || len(filtered.Events) != 0 {
		t.Fatalf("partial batch bypassed source filter: %+v %v", filtered.Events, err)
	}
	// A later delivered part completes the batch without re-importing the first.
	appendTraffic(t, dir, trafficPart(t, "r", 2, 1, 2, "192.0.2.10", "static.figma.com", "udp", trafficWindow(t, 31, 0, 2_000_000)))
	r, err = Query(dir, Filter{}, time.Now())
	if err != nil || len(r.TrafficGaps) != 1 || r.ServiceBandwidth[0].PeakDownloadRate != 2_000_000 {
		t.Fatalf("late part=%+v %v", r, err)
	}
}

func TestTrafficRuntimeUnknownSourceAndCrossDomainServices(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "services.json"), []byte(`[{"name":"design","domains":["figma.com","figma.site"]}]`), 0600); err != nil {
		t.Fatal(err)
	}
	appendTraffic(t, dir,
		trafficPart(t, "r1", 1, 0, 3, "192.0.2.10", "static.figma.com", "tcp", trafficWindow(t, 1, 0, 10)),
		trafficPart(t, "r1", 1, 1, 3, "192.0.2.10", "example.figma.site", "udp", trafficWindow(t, 1, 0, 20)),
		trafficPart(t, "r1", 1, 2, 3, "", "www.figma.com", "tcp", trafficWindow(t, 1, 0, 9000)),
		trafficPart(t, "r2", 1, 0, 1, "192.0.2.10", "www.figma.com", "tcp", trafficWindow(t, 1, 0, 40)))
	r, err := Query(dir, Filter{Service: "design"}, time.Now())
	if err != nil || len(r.ServiceBandwidth) != 2 || r.UnattributedTrafficParts != 1 {
		t.Fatalf("rows=%+v %v", r, err)
	}
	if r.ServiceBandwidth[0].PeakDownloadRate != 30 || r.ServiceBandwidth[1].PeakDownloadRate != 40 || r.ServiceBandwidth[0].ServiceMapSHA256 == "" {
		t.Fatalf("runtime merged=%+v", r.ServiceBandwidth)
	}
	resolver := serviceResolver{}
	for host, want := range map[string]string{"static.figma.com": "figma.com", "a.service.co.uk": "service.co.uk", "one.github.io": "one.github.io", "192.0.2.1": "192.0.2.1"} {
		got, _ := resolver.resolve(host)
		if got != want {
			t.Fatalf("%s=%s", host, got)
		}
	}
}

func TestTrafficInvalidAndConflictingPartsFailWithoutCursorAdvance(t *testing.T) {
	dir := t.TempDir()
	wire := trafficPart(t, "r", 1, 0, 1, "192.0.2.10", "figma.com", "tcp", trafficWindow(t, 1, 0, 12))
	appendTraffic(t, dir, wire)
	bad := strings.Replace(wire, `"download":12`, `"download":13`, 1)
	e, err := Parse(bad, time.Now(), "conflict", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := withStore(dir, true, func(s *store) error { _, err := s.append([]Event{*e}, nil); return err }); err == nil {
		t.Fatal("conflicting repeated part accepted")
	}
	for _, change := range []struct{ from, to string }{{`"duration":"1s"`, `"duration":"0s"`}, {`"part_count":1`, `"part_count":0`}, {`"connections":1`, `"connections":0`}, {`"download":12`, `"download":-1`}, {`"source_ip":"192.0.2.10"`, `"source_ip":"bad"`}} {
		if _, err := Parse(strings.Replace(wire, change.from, change.to, 1), time.Now(), "invalid", ""); err == nil {
			t.Fatalf("invalid %s accepted", change.to)
		}
	}
}

func TestTrafficMaintainedProducerFixture(t *testing.T) {
	path := os.Getenv("MIHOMO_TRAFFIC_FIXTURE")
	if path == "" {
		t.Skip("explicit maintained producer fixture not supplied")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var parts []json.RawMessage
	if err = json.Unmarshal(data, &parts); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for _, p := range parts {
		appendTraffic(t, dir, TrafficPrefix+string(p))
	}
	r, err := Query(dir, Filter{SourceIP: "192.0.2.10", Service: "figma.com", IncludeEvents: true}, time.Now())
	if err != nil || len(r.ServiceBandwidth) != 1 || len(r.TrafficGaps) != 0 {
		t.Fatalf("producer query=%+v %v", r, err)
	}
	v := r.ServiceBandwidth[0]
	if v.PeakDownloadRate != 20_000_000 || v.NoDownloadDuration != "28s" || v.Download != 30_000_000 {
		t.Fatal(fmt.Sprintf("producer aggregate=%+v", v))
	}
}

func TestTrafficAddsIndexesWithoutLosingOldObservationStore(t *testing.T) {
	dir := t.TempDir()
	at := timestamp(t, "2026-12-05T16:00:00+08:00")
	e, err := Parse(payload(at.Format(time.RFC3339Nano), "first_reply", "legacy-flow"), at, "old-archive", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := withStore(dir, true, func(s *store) error {
		if _, err := s.append([]Event{*e}, nil); err != nil {
			return err
		}
		for _, b := range [][]byte{trafficBatchBucket, trafficTimeBucket} {
			if err := s.tx.DeleteBucket(b); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	r, err := Query(dir, Filter{IncludeEvents: true}, at)
	if err != nil || len(r.Events) != 1 || r.Events[0].ID != e.ID {
		t.Fatalf("old store unreadable: %v %+v", err, r)
	}
	appendTraffic(t, dir, trafficPart(t, "r", 1, 0, 1, "192.0.2.10", "www.figma.com", "tcp", trafficWindow(t, 1, 0, 10)))
	r, err = Query(dir, Filter{IncludeEvents: true}, at)
	if err != nil || len(r.Events) != 2 || len(r.ServiceBandwidth) != 1 {
		t.Fatalf("upgrade lost old events: %v %+v", err, r)
	}
}

func TestTrafficUsesMeasuredClockDurationRatherThanWallTime(t *testing.T) {
	dir := t.TempDir()
	w := trafficWindow(t, 1, 0, 20_000_000)
	w.Start = w.At.Add(time.Minute) // Clock corrected backwards; monotonic duration remains 1s.
	appendTraffic(t, dir, trafficPart(t, "r", 1, 0, 1, "192.0.2.10", "www.figma.com", "tcp", w))
	r, err := Query(dir, Filter{}, time.Now())
	if err != nil || len(r.ServiceBandwidth) != 1 || r.ServiceBandwidth[0].PeakDownloadRate != 20_000_000 || r.ServiceBandwidth[0].ObservedDuration != "1s" {
		t.Fatalf("wall clock changed measurement: %+v %v", r, err)
	}
}
