package smartobserve

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func timestamp(t *testing.T, value string) time.Time {
	t.Helper()
	at, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		t.Fatal(err)
	}
	return at
}

func payload(at, event, flow string) string {
	return fmt.Sprintf(`%s{"schema_version":1,"at":%q,"event":%q,"flow_id":%q,"core_version":"smart-test","group":"ChatGPT 台灣優先","node":"[03] 台湾01|1.5X","target":"GeoSite [openai]","destination":"*.chat.openai.com","network":"udp","address_family":"ipv4"}`, Prefix, at, event, flow)
}

func writeArchive(t *testing.T, dir, name string, records ...map[string]any) string {
	t.Helper()
	p := filepath.Join(dir, name)
	f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for _, r := range records {
		if err := json.NewEncoder(f).Encode(r); err != nil {
			t.Fatal(err)
		}
	}
	return p
}

func TestLegacyPreservesNanosecondsAndUnknownCounters(t *testing.T) {
	line := `time="2026-12-04T12:45:56.563904830+08:00" level=warning msg="[SmartMonitor] Denied unanswered UDP exit: group=[ChatGPT 台灣優先] node=[[03] [vless]台湾01|1.5X [Statsig TW]] wildcard=[*.chat.openai.com] target=[GeoSite [openai]] duration=[5.999993s] upload=[2400] until=[2026-12-04T12:50:56+08:00]"`
	received := timestamp(t, "2026-12-05T03:57:27+08:00")
	e, err := Parse(line, received, "report", "smart-old")
	if err != nil {
		t.Fatal(err)
	}
	if e.OriginalAt != "2026-12-04T12:45:56.563904830+08:00" || e.Node != "[03] [vless]台湾01|1.5X [Statsig TW]" || e.TimeBasis != "source" || *e.UploadedBytes != 2400 || !e.ReceivedAt.Equal(received) {
		t.Fatalf("event=%+v", e)
	}
	dir := t.TempDir()
	if err := withStore(dir, true, func(s *store) error { _, err := s.append([]Event{*e}, nil); return err }); err != nil {
		t.Fatal(err)
	}
	r, err := Query(dir, Filter{}, received.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Rows) != 1 || r.Rows[0].CooldownEvents != 1 || r.Rows[0].ObservedSentFlows != nil || r.Rows[0].AttemptTotal != nil || r.CoverageComplete {
		t.Fatalf("result=%+v", r)
	}
}

func TestIncrementalCollectionRestartAndLateReply(t *testing.T) {
	archive, dir := t.TempDir(), t.TempDir()
	now := timestamp(t, "2026-12-05T00:01:00+08:00")
	var records []map[string]any
	for i, event := range []string{"association_opened", "first_write", "no_reply", "first_reply", "association_closed"} {
		at := now.Add(time.Duration(i) * time.Second).Format(time.RFC3339Nano)
		records = append(records, map[string]any{"received_at": now.Add(time.Duration(i+10) * time.Second), "kind": "log", "message": payload(at, event, "flow-1")})
	}
	p := writeArchive(t, archive, "mihomo-20261204T1601Z-a.jsonl", records...)
	n, err := Collect(dir, archive, now.Add(time.Minute))
	if err != nil || n != 5 {
		t.Fatalf("collect=%d %v", n, err)
	}
	for i := 0; i < 2; i++ {
		n, err = Collect(dir, archive, now.Add(2*time.Minute))
		if err != nil || n != 0 {
			t.Fatalf("repeat=%d %v", n, err)
		}
	}
	// A duplicate in another segment is the same occurrence, not a new sample.
	writeArchive(t, archive, "mihomo-20261204T1602Z-b.jsonl", records[1])
	n, err = Collect(dir, archive, now.Add(3*time.Minute))
	if err != nil || n != 0 {
		t.Fatalf("duplicate=%d %v", n, err)
	}
	r, err := Query(dir, Filter{IncludeEvents: true, Group: "ChatGPT 台灣優先", CoreVersion: "smart-test"}, now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Events) != 5 || len(r.Rows) != 1 {
		t.Fatalf("result=%+v", r)
	}
	row := r.Rows[0]
	if *row.ObservedSentFlows != 1 || *row.ObservedRepliedFlows != 1 || *row.ObservedNoReplyFlows != 1 || *row.ObservedLateReplyFlows != 1 || *row.ObservedClosedFlows != 1 || row.AttemptTotal != nil {
		t.Fatalf("row=%+v", row)
	}
	if !r.Events[0].At.Equal(now) || !r.Events[0].ReceivedAt.Equal(now.Add(10*time.Second)) {
		t.Fatal("receipt replaced occurrence time")
	}
	// Incomplete source tail is not committed. Complete it and read it once.
	f, err := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(map[string]any{"received_at": now, "kind": "log", "message": payload(now.Format(time.RFC3339Nano), "first_write", "flow-2")})
	f.Write(data)
	f.Close()
	n, err = Collect(dir, archive, now)
	if err != nil || n != 0 {
		t.Fatalf("partial=%d %v", n, err)
	}
	f, _ = os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0600)
	f.WriteString("\n")
	f.Close()
	n, err = Collect(dir, archive, now)
	if err != nil || n != 1 {
		t.Fatalf("completed=%d %v", n, err)
	}
}

func TestMalformedRecordDoesNotCommitCursor(t *testing.T) {
	archive, dir := t.TempDir(), t.TempDir()
	now := time.Now()
	p := writeArchive(t, archive, "mihomo-20261204T1601Z-a.jsonl", map[string]any{"received_at": now, "kind": "log", "message": Prefix + `{"schema_version":2}`})
	if _, err := Collect(dir, archive, now); err == nil {
		t.Fatal("malformed structured observation accepted")
	}
	os.Remove(p)
	writeArchive(t, archive, filepath.Base(p), map[string]any{"received_at": now, "kind": "log", "message": payload(now.Format(time.RFC3339Nano), "first_write", "fixed")})
	if n, err := Collect(dir, archive, now); err != nil || n != 1 {
		t.Fatalf("cursor advanced after failure: %d %v", n, err)
	}
}

func TestCrossMidnightImportVersionsAndDedup(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(t.TempDir(), "report.txt")
	at := "2026-12-04T23:59:59.123456780+08:00"
	line := fmt.Sprintf(`time=%q level=warning msg="[SmartMonitor] Denied unanswered UDP exit: group=[test] node=[[03] node] wildcard=[*.test] target=[GeoSite [test]] duration=[5s] upload=[128] until=[2026-12-05T00:04:59+08:00]"`, at)
	udp, _ := json.Marshal(map[string]any{"at": at, "group": "test", "node": "[03] node", "destination": "*.test", "mihomo_version": "old-before-update"})
	data, _ := json.Marshal(map[string]any{"collected_at": "2026-12-05T00:57:31+08:00", "evidence": map[string]any{"mihomo_log": map[string]any{"lines": []string{line}}, "udp_reply_observations": map[string]any{"lines": []string{string(udp)}}}})
	os.WriteFile(path, []byte("# Masked report\n```json\n"+string(data)+"\n```\n"), 0600)
	if n, err := ImportReport(dir, path); err != nil || n != 2 {
		t.Fatalf("import=%d %v", n, err)
	}
	if n, err := ImportReport(dir, path); err != nil || n != 0 {
		t.Fatalf("duplicate import=%d %v", n, err)
	}
	r, err := Query(dir, Filter{Since: timestamp(t, "2026-12-04T23:59:00+08:00"), Until: timestamp(t, "2026-12-05T00:00:00+08:00"), IncludeEvents: true}, timestamp(t, "2026-12-05T01:00:00+08:00"))
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Events) != 1 || r.Events[0].CoreVersion != "old-before-update" || r.Events[0].OriginalAt != at {
		t.Fatalf("events=%+v", r.Events)
	}
	r, err = Query(dir, Filter{Since: timestamp(t, "2026-12-05T00:00:00+08:00")}, time.Now())
	if err != nil || len(r.Rows) != 0 {
		t.Fatal("collection time was used as occurrence time")
	}
}

func TestGapAndTruncationRemainVisible(t *testing.T) {
	archive, dir := t.TempDir(), t.TempDir()
	now := time.Now()
	p := writeArchive(t, archive, "mihomo-20261204T1601Z-a.jsonl", map[string]any{"received_at": now, "kind": "gap", "reason": "collector_queue_overflow", "count": 7})
	if n, err := Collect(dir, archive, now); err != nil || n != 1 {
		t.Fatalf("gap=%d %v", n, err)
	}
	os.Truncate(p, 0)
	if n, err := Collect(dir, archive, now.Add(time.Second)); err != nil || n != 1 {
		t.Fatalf("truncate=%d %v", n, err)
	}
	r, err := Query(dir, Filter{}, now)
	if err != nil || len(r.Gaps) != 2 || r.CoverageComplete {
		t.Fatalf("result=%+v err=%v", r, err)
	}
}

func TestDatabaseCorruptionIsExplicitAndFilesArePrivate(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	e, err := Parse(payload(now.Format(time.RFC3339Nano), "first_write", "test"), now, "test", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := withStore(dir, true, func(s *store) error { _, err := s.append([]Event{*e}, nil); return err }); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "observations.db")
	info, _ := os.Stat(p)
	if info.Mode().Perm() != 0600 {
		t.Fatalf("mode=%o", info.Mode().Perm())
	}
	if err := os.WriteFile(p, []byte("corrupted observation database"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Query(dir, Filter{}, now); err == nil {
		t.Fatal("corrupt database accepted")
	}

}

func TestPeriodicRunCancellation(t *testing.T) {
	archive, dir := t.TempDir(), t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := Run(ctx, dir, archive, time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if err := Run(ctx, dir, archive, 0); err == nil {
		t.Fatal("non-positive polling interval accepted")
	}
}

func TestUnrelatedLogPayloadDoesNotEnterObservationParser(t *testing.T) {
	for _, line := range []string{`[DNS] completed time=5ms`, `msg="unrelated" time=not-a-timestamp`, `unrelated {"event":"first_reply"}`} {
		if event, err := Parse(line, time.Now(), "archive", ""); err != nil || event != nil {
			t.Fatalf("unrelated log was parsed: %q %+v %v", line, event, err)
		}
	}
}

func TestDatabaseRollbackAndUnknownVersionEnrichment(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	e, err := finish(Event{SchemaVersion: 1, Event: "cooldown", At: now, Group: "group", Node: "node", Destination: "*.test", Network: "udp"}, now, "source")
	if err != nil {
		t.Fatal(err)
	}
	if err := withStore(dir, true, func(s *store) error { _, err := s.append([]Event{e}, nil); return err }); err != nil {
		t.Fatal(err)
	}
	e.CoreVersion = "known-version"
	if err := withStore(dir, true, func(s *store) error { _, err := s.append([]Event{e}, nil); return err }); err != nil {
		t.Fatal(err)
	}
	r, err := Query(dir, Filter{IncludeEvents: true}, now)
	if err != nil || len(r.Events) != 1 || r.Events[0].CoreVersion != "known-version" {
		t.Fatalf("enrichment=%+v %v", r, err)
	}
	before := r.Events[0].ID
	e.CoreVersion = "conflicting-version"
	if err := withStore(dir, true, func(s *store) error { _, err := s.append([]Event{e}, &cursor{Path: "source", Offset: 123}); return err }); err == nil {
		t.Fatal("conflicting attribution accepted")
	}
	if err := withStore(dir, false, func(s *store) error {
		offset, err := s.offset("source")
		if err != nil {
			return err
		}
		if offset != 0 {
			t.Fatalf("failed transaction committed cursor %d", offset)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	r, err = Query(dir, Filter{IncludeEvents: true}, now)
	if err != nil || len(r.Events) != 1 || r.Events[0].ID != before || r.Events[0].CoreVersion != "known-version" {
		t.Fatalf("rollback=%+v %v", r, err)
	}
}

func TestDatabaseRejectsSymlinkAndTimeIndexExcludesUntil(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(t.TempDir(), "other")
	if err := os.WriteFile(target, []byte("unchanged"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(dir, "observations.db")); err != nil {
		t.Fatal(err)
	}
	if err := withStore(dir, true, func(*store) error { return nil }); err == nil {
		t.Fatal("symlink database accepted")
	}
	got, _ := os.ReadFile(target)
	if string(got) != "unchanged" {
		t.Fatal("symlink target modified")
	}
	dir = t.TempDir()
	at := timestamp(t, "2026-12-05T00:00:00.000000001+08:00")
	e, _ := Parse(payload(at.Format(time.RFC3339Nano), "first_write", "boundary"), at, "test", "")
	if err := withStore(dir, true, func(s *store) error { _, err := s.append([]Event{*e}, nil); return err }); err != nil {
		t.Fatal(err)
	}
	r, err := Query(dir, Filter{Since: at, Until: at.Add(time.Nanosecond), IncludeEvents: true}, at)
	if err != nil || len(r.Events) != 1 {
		t.Fatalf("inclusive since=%+v %v", r, err)
	}
	r, err = Query(dir, Filter{Until: at, IncludeEvents: true}, at)
	if err != nil || len(r.Events) != 0 {
		t.Fatalf("exclusive until=%+v %v", r, err)
	}
}
