package smartobserve

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

const fallbackLine = "[Smart] Fallback: group=[main] backup=[full] event=dial-failed attempted=1"

func fallbackExample(t *testing.T, stage FallbackStage) string {
	t.Helper()
	b, err := json.Marshal(stage)
	if err != nil {
		t.Fatal(err)
	}
	prefix := fallbackPrefix
	if stage.Phase == "primary" {
		prefix = fallbackLine + " " + prefix
	}
	return prefix + string(b)
}

func TestFallbackLegacyDoesNotGuessOrDoubleCount(t *testing.T) {
	dir := t.TempDir()
	at := time.Now().UTC()
	writeArchive(t, dir, "mihomo-legacy.jsonl",
		map[string]any{"kind": "log", "message": fallbackLine, "received_at": at},
		map[string]any{"kind": "log", "message": "[UDP] dial private domain error: i/o timeout\nSmart fallback \"full\": context deadline exceeded", "received_at": at},
		map[string]any{"kind": "gap", "received_at": at},
		map[string]any{"kind": "log", "message": fallbackLine, "received_at": at.Add(time.Second)})
	r, err := ReplayFallbacks(dir, at, at.Add(time.Second), true)
	if r.ArchiveRecords != 3 || !KeepInArchive(fallbackLine) {
		t.Fatalf("legacy window records=%d", r.ArchiveRecords)
	}
	if err != nil || r.LegacySingle != 1 || r.LegacyHandoffs != 1 || r.Handoffs != 1 || r.ArchiveGaps != 1 || len(r.Networks) != 1 || r.Networks["unknown"] != 1 || r.BothTimeouts["udp"] != 1 || r.JoinedFailures["udp"] != 1 || len(r.BackupOutcomes) > 0 || len(r.Events) > 0 || len(r.SingleLaunches) > 0 {
		t.Fatalf("%+v %v", r, err)
	}
	b, _ := json.Marshal(r)
	if strings.Contains(string(b), "private domain") {
		t.Fatal("raw warning disclosed")
	}
}

func TestFallbackReplayOutOfOrderAndRetries(t *testing.T) {
	dir := t.TempDir()
	at := time.Now().UTC()
	logAt := func(second int, msg string) map[string]any {
		return map[string]any{"kind": "log", "message": msg, "received_at": at.Add(time.Second * time.Duration(second))}
	}
	a := FallbackStage{SchemaVersion: 1, RequestID: "r", Handoff: 1, Group: "main", Backup: "full", Network: "udp", Trigger: "dial-failed", Phase: "primary", Outcome: "refused", Selection: "cached", Members: 47, Candidates: 1, Rounds: 1, Launches: 5, Distinct: 1}
	b := a
	b.Phase = "backup"
	b.Outcome = "connected"
	b.FlowID = "udp1"
	b.Launches = 1
	b.Selection = "fresh"
	c := a
	c.Handoff = 2
	c.Candidates = 0
	c.Launches = 0
	c.Shared = 1
	c.Selection = "follower"
	d := b
	d.Handoff = 3
	d.FlowID = "udp3"
	first := fallbackExample(t, a)
	if !KeepInArchive(first) || !KeepInArchive(fallbackExample(t, b)) || KeepInArchive("unrelated debug message") {
		t.Fatal("archive retention")
	}
	if e, err := Parse(first, at, "raw", ""); e != nil || err != nil {
		t.Fatal("fallback trained scores", e, err)
	}
	if e, err := Parse(strings.ReplaceAll(first, "main", Prefix), at, "raw", ""); e != nil || err != nil {
		t.Fatal("fallback group name was parsed as an observation", e, err)
	}
	writeArchive(t, dir, "mihomo-a.jsonl", logAt(7, fallbackExample(t, d)), logAt(5, fallbackExample(t, c)), logAt(2, fallbackExample(t, b)),
		logAt(3, Prefix+`{"schema_version":1,"event":"first_reply","network":"udp","downloaded_bytes":3,"flow_id":"udp1"}`))
	writeArchive(t, dir, "mihomo-z.jsonl", logAt(0, first), logAt(1, first))
	r, err := ReplayFallbacks(dir, at, at.Add(time.Minute), true)
	if err != nil || r.Handoffs != 2 || r.IdentifiedRequests != 1 || r.Duplicates != 1 || r.MissingBackup != 1 || r.MissingPrimary != 1 || r.Networks["udp"] != 2 || r.SingleSelections["cached"] != 1 || r.SingleLaunches[0] != 1 || r.SingleLaunches[5] != 1 || r.BackupOutcomes["connected"] != 1 || r.Responses["udp"] != 1 || len(r.Events) != 3 || !r.Events[0].At.Equal(at) || !r.Events[0].ResponseObserved || r.Events[1].ResponseObserved {
		t.Fatalf("%+v %v", r, err)
	}
	b.Network = "tcp"
	writeArchive(t, dir, "mihomo-z.jsonl", logAt(1, fallbackExample(t, b)))
	if _, err := ReplayFallbacks(dir, at, at.Add(time.Minute), false); err == nil {
		t.Fatal("inconsistent duplicate accepted")
	}
}

func TestFallbackReplayDistinguishesReusedWinFromRetry(t *testing.T) {
	dir := t.TempDir()
	at := time.Now().UTC()
	for i, row := range []struct {
		request, ref, outcome string
	}{
		{"a", "first", "request-deadline"},
		{"a", "first", "attempt-deadline"}, // tunnel retry
		{"b", "first", "request-deadline"},
		{"c", "first", "request-deadline"},
		{"c", "second", "request-deadline"}, // new election
		{"d", "second", "reset"},
		{"e", "", "attempt-deadline"}, // no publication evidence
	} {
		s := FallbackStage{
			SchemaVersion: 1, RequestID: row.request, Handoff: uint64(i + 1),
			Group: "main", Backup: "full", Network: "udp", Phase: "primary",
			Trigger: "dial-failed", Outcome: row.outcome, Selection: "cached",
			CacheRef: row.ref, Members: 25, Candidates: 1, Launches: 1, Rounds: 1, Distinct: 1,
		}
		writeArchive(t, dir, "mihomo-cache.jsonl", map[string]any{
			"kind": "log", "received_at": at.Add(time.Duration(i) * time.Second), "message": fallbackExample(t, s),
		})
	}
	r, err := ReplayFallbacks(dir, at, at.Add(time.Minute), false)
	want := CachedDeadlines{Publications: 2, RequestPairs: 4, Repeated: 1, PeakRequests: 3}
	if err != nil || r.Handoffs != 7 || r.IdentifiedRequests != 5 || r.CacheDeadlines["udp"] != want || len(r.CacheDeadlines) != 1 {
		t.Fatal(r, err)
	}
}

func TestFallbackReplaySeparatesDeliveryAndFirstRead(t *testing.T) {
	dir := t.TempDir()
	at := time.Now().UTC()
	for i, id := range []string{"ff-1", "ff-2", "ff-3", "ff-4"} {
		a := FallbackStage{SchemaVersion: 1, RequestID: id, Handoff: 1, Network: "tcp", Group: "a", Backup: "b", Phase: "primary", Trigger: "dial-failed", Outcome: "failed", Selection: "fresh", Members: 50, Candidates: 2, Rounds: 1, Distinct: 2, Launches: 2}
		b := a
		b.Phase = "backup"
		b.Outcome = "connected"
		b.FlowID = id
		msg := "[SmartTiming] phase=[first-read] trace=[" + id + "] group=[b] error=[none]"
		stamp := at.Add(3 * time.Second)
		switch i {
		case 1:
			msg = strings.Replace(msg, "none", "EOF", 1)
		case 2:
			stamp = at
		case 3:
			msg = "unrelated"
		}
		writeArchive(t, dir, "mihomo-trace.jsonl",
			map[string]any{"kind": "log", "message": fallbackExample(t, a), "received_at": at.Add(time.Second)},
			map[string]any{"kind": "log", "message": fallbackExample(t, b), "received_at": at.Add(2 * time.Second)},
			map[string]any{"kind": "log", "message": msg, "received_at": stamp})
	}
	r, err := ReplayFallbacks(dir, at, at.Add(time.Minute), false)
	if err != nil || r.Handoffs != 4 || r.BackupOutcomes["connected"] != 4 || r.Responses["tcp"] != 1 || len(r.Events) != 0 {
		t.Fatal(r, err)
	}
}

func TestFallbackReplayRejectsMalformedEvidence(t *testing.T) {
	a := FallbackStage{SchemaVersion: 1, RequestID: "a", Handoff: 1, Network: "tcp", Group: "a", Backup: "b", Phase: "primary", Trigger: "dial-failed", Outcome: "failed", Selection: "fresh", Members: 2, Candidates: 1, Rounds: 1, Distinct: 1, Launches: 1}
	raw := fallbackExample(t, a)
	for _, bad := range []string{strings.Replace(raw, `"launches":1`, `"launches":null`, 1), strings.Replace(raw, `"members":2`, `"other":2`, 1), strings.Replace(raw, `"schema_version":1`, `"schema_version":2`, 1), strings.Replace(raw, `"candidates":1`, `"candidates":3`, 1), fallbackLine + " bad"} {
		dir := t.TempDir()
		at := time.Now().UTC()
		writeArchive(t, dir, "mihomo-bad.jsonl", map[string]any{"kind": "log", "message": bad, "received_at": at})
		if _, err := ReplayFallbacks(dir, at, at.Add(time.Second), true); err == nil {
			t.Fatal("accepted malformed evidence", bad)
		}
	}
}
