package smartobserve

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRetainedExportReadsLegacyWithoutMigrationAndHonorsWindow(t *testing.T) {
	dir := t.TempDir()
	now := timestamp(t, "2026-12-10T16:00:45Z")
	since := now.Add(-12 * time.Hour)
	for i, at := range []time.Time{since.Add(-time.Second), since, now.Add(-time.Second), now} {
		putStoredEvents(t, dir, storedTraffic(t, at, uint64(i+1), 0, 1, "proxy", uint64(i+1), 1024))
	}
	events, summaries, err := RetainedEvidence(dir, since, now)
	if err != nil || len(events) != 2 || len(summaries) != 0 {
		t.Fatalf("retained legacy read: events=%d summaries=%d err=%v", len(events), len(summaries), err)
	}
	if _, err := os.Stat(filepath.Join(dir, "storage-layout.json")); !os.IsNotExist(err) {
		t.Fatal("read migrated or maintained the store")
	}
	if err := PrepareStorage(dir, now); err != nil {
		t.Fatal(err)
	}
	if _, err := MaintainStorage(dir, now); err != nil {
		t.Fatal(err)
	}
	events, summaries, err = RetainedEvidence(dir, since, now)
	if err != nil || len(events) == 0 {
		t.Fatalf("managed read failed: %v", err)
	}
	for _, e := range events {
		if e.At.Before(since) || !e.At.Before(now) {
			t.Fatalf("event outside requested window: %s", e.At)
		}
	}
	for _, row := range summaries {
		if row.Minute.Before(since) || row.Minute.Add(time.Minute).After(now) {
			t.Fatalf("partial minute escaped time cap: %s", row.Minute)
		}
	}
}
