package smartobserve

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"localclash/internal/logarchive"
)

func TestLiveWindowSimulatedDay(t *testing.T) {
	now := time.Unix(1800000000, 0).UTC()
	live := NewLiveWindow(LiveBudget)
	dev := NewDeveloper(t.TempDir(), t.TempDir())
	for i := 1; i <= 24*60*2; i++ {
		now = now.Add(30 * time.Second)
		e := shadowTestPart(t, uint64(i), 0, 1, "release-assets.githubusercontent.com", "192.0.2.10", "tcp", []string{"exit", "smart"}, shadowWindowAt(now, uint64(i), 2000000, uint64(i)))
		b, _ := json.Marshal(e)
		r := logarchive.Record{Kind: "log", Message: TrafficPrefix + string(b), ReceivedAt: now}
		live.Add(r)
		dev.Offer(r)
		live.Add(logarchive.Record{Kind: "log", Message: "[DNS] unknown", ReceivedAt: now})
		if len(live.batches) > int(liveHorizon/(30*time.Second))+1 || live.used > LiveBudget || live.losses != 0 {
			t.Fatalf("window grew past horizon at poll %d", i)
		}
	}
	if len(dev.records) != 0 {
		t.Fatal("disabled developer queue received records")
	}
	if s := live.Stats(now.Add(liveHorizon + time.Second)); s.Bytes != 0 {
		t.Fatalf("expired bytes: %d", s.Bytes)
	}
}

func TestLiveLossAndDeveloperBackpressure(t *testing.T) {
	now := time.Now()
	e := storedTraffic(t, now, 1, 0, 1, "node", 1, 1000000)
	b, _ := json.Marshal(e)
	rec := logarchive.Record{Kind: "log", Message: TrafficPrefix + string(b), ReceivedAt: now}
	live := NewLiveWindow(100)
	live.Add(rec)
	if s := live.Stats(now); s.Losses != 1 || s.Bytes != 0 || s.State != "degraded" {
		t.Fatal(s)
	}
	live = NewLiveWindow(LiveBudget)
	d := NewDeveloper(t.TempDir(), t.TempDir())
	d.enabled.Store(true)
	for i := 0; i < cap(d.records)+10; i++ {
		d.Offer(rec)
	}
	live.Add(rec)
	if d.Status().Dropped != 10 || live.Stats(now).State != "healthy" {
		t.Fatal("developer overflow affected scoring")
	}
	live.Add(logarchive.Record{Kind: "gap", ReceivedAt: now})
	if s := live.Stats(now); s.Bytes != 0 || s.Losses != 1 {
		t.Fatal(s)
	}
}

func TestDevDisabledRetainsThenExpiresWithoutSummary(t *testing.T) {
	dir := t.TempDir()
	now := time.Now().UTC()
	p := StoragePolicy{SchemaVersion: 1, DeveloperRaw: true, NormalBudget: DefaultStorageBudget}
	must := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	must(WriteStoragePolicy(dir, p))
	must(PrepareStorage(dir, now))
	putStoredEvents(t, dir, storedTraffic(t, now, 1, 0, 1, "node", 1, 20))
	path := filepath.Join(dir, "bounded", "state.db")
	must(os.Truncate(path, 16<<20))
	p.DeveloperRaw = false
	must(WriteStoragePolicy(dir, p))
	must(expireDeveloper(dir, now))
	entries, _, err := RetainedEvidence(dir, now.Add(-time.Minute), now.Add(time.Minute))
	must(err)
	if len(entries) != 1 {
		t.Fatalf("disabled mode purged recent evidence: %d", len(entries))
	}
	must(expireDeveloper(dir, now.Add(12*time.Minute)))
	entries, summaries, err := RetainedEvidence(dir, now.Add(-time.Minute), now.Add(13*time.Minute))
	must(err)
	if len(entries)+len(summaries) != 0 {
		t.Fatal("expired evidence retained or rolled up after disabling")
	}
}
