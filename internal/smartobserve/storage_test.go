package smartobserve

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func storedTraffic(t *testing.T, at time.Time, batch, part, count uint64, node string, flow uint64, bytes int64) Event {
	t.Helper()
	e := Event{SchemaVersion: 1, Event: "traffic_sample", At: at, CoreVersion: "test-core", SourceIP: "192.0.2.10", Destination: "www.figma.com", Network: "tcp", AddressFamily: "ipv4", Traffic: &TrafficSample{RuntimeID: "runtime", ConfigurationID: "config", BatchSequence: batch, PartIndex: part, PartCount: count, Chains: []string{node, "smart", "app"}}}
	for i := 0; i < 10; i++ {
		start := at.Add(time.Duration(i-10) * time.Second)
		e.Traffic.Windows = append(e.Traffic.Windows, TrafficWindow{FirstFlow: flow, LastFlow: flow, Sequence: batch*10 + uint64(i), Start: start, At: start.Add(time.Second), Duration: "1s", Connections: 1, Download: bytes})
	}
	b, _ := json.Marshal(e)
	p, err := Parse(TrafficPrefix+string(b), at, "test-source", "")
	if err != nil {
		t.Fatal(err)
	}
	return *p
}

func putStoredEvents(t *testing.T, dir string, events ...Event) {
	t.Helper()
	if err := withStore(dir, true, func(s *store) error { _, err := s.append(events, nil); return err }); err != nil {
		t.Fatal(err)
	}
}

func TestBoundedMigrationPreservesLiveAdviceAndPreventsResurrection(t *testing.T) {
	dir := t.TempDir()
	now := timestamp(t, "2026-12-09T10:20:00+08:00")
	old := storedTraffic(t, now.Add(-time.Hour), 1, 0, 1, "old", 1, 9_000_000)
	putStoredEvents(t, dir, old,
		storedTraffic(t, now.Add(-150*time.Second), 2, 0, 1, "slow", 2, 200_000),
		storedTraffic(t, now.Add(-120*time.Second), 3, 0, 1, "slow", 3, 200_000),
		storedTraffic(t, now.Add(-90*time.Second), 4, 0, 1, "fast", 4, 2_000_000),
		storedTraffic(t, now.Add(-60*time.Second), 5, 0, 1, "fast", 5, 2_000_000))
	engine := new(AdviceEngine)
	before, err := engine.Update(dir, now)
	if err != nil {
		t.Fatal(err)
	}
	positive := false
	for _, row := range before.RelativeRows {
		if row.Points > 0 {
			positive = true
		}
	}
	if !positive {
		t.Fatal("baseline has no positive relative comparison")
	}
	if err := PrepareStorage(dir, now); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "observations.db")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("legacy DB not reclaimed: %v", err)
	}
	status, err := MaintainStorage(dir, now)
	if err != nil {
		t.Fatal(err)
	}
	after, err := engine.Update(dir, now)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before.Rows, after.Rows) || !reflect.DeepEqual(before.RelativeRows, after.RelativeRows) || !reflect.DeepEqual(before.TrafficGaps, after.TrafficGaps) {
		t.Fatalf("migration changed live advice\nbefore=%+v\nafter=%+v", before, after)
	}
	fresh, err := new(AdviceEngine).Update(dir, now)
	if err != nil || !reflect.DeepEqual(after.RelativeRows, fresh.RelativeRows) {
		t.Fatalf("restart changed advice: %v", err)
	}
	if status.BudgetBytes != 64<<20 || status.DetailBytes+status.SummaryBytes+status.StateBytes >= status.BudgetBytes {
		t.Fatalf("invalid bounded usage: %+v", status)
	}
	query, err := Query(dir, Filter{IncludeEvents: true}, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(query.Events) != 4 || len(query.MinuteSummaries) == 0 {
		t.Fatalf("missing live detail or historical summary: %+v", query)
	}
	summaries, _ := json.Marshal(query.MinuteSummaries)
	// Both report replay and recreated archive filenames must hit the same
	// retirement watermark, independent of new receipt/source identities.
	old.ReceivedAt, old.Source = now, "recreated-source"
	putStoredEvents(t, dir, old)
	if err := PrepareStorage(dir, now); err != nil {
		t.Fatal(err)
	}
	if _, err := MaintainStorage(dir, now); err != nil {
		t.Fatal(err)
	}
	query, err = Query(dir, Filter{IncludeEvents: true}, now)
	if err != nil {
		t.Fatal(err)
	}
	replayed, _ := json.Marshal(query.MinuteSummaries)
	if len(query.Events) != 4 || string(summaries) != string(replayed) {
		t.Fatal("old data resurrected or historical summary was counted twice")
	}
	// A running engine must observe new journal entries after layout change.
	putStoredEvents(t, dir, storedTraffic(t, now.Add(-time.Second), 6, 0, 1, "fast", 6, 100_000))
	incremental, err := engine.Update(dir, now)
	if err != nil {
		t.Fatal(err)
	}
	restarted, err := new(AdviceEngine).Update(dir, now)
	if err != nil || !reflect.DeepEqual(incremental.RelativeRows, restarted.RelativeRows) {
		t.Fatalf("live engine missed post-migration data: %v", err)
	}
}

func TestSegmentRetirementIsAtomicAndSummariesExpire(t *testing.T) {
	dir := t.TempDir()
	at := timestamp(t, "2026-12-09T10:00:30+08:00")
	if err := PrepareStorage(dir, at); err != nil {
		t.Fatal(err)
	}
	// Two source commits contribute hosts to one logical batch and one second.
	a := storedTraffic(t, at, 1, 0, 2, "exit", 1, 8_000_000)
	b := storedTraffic(t, at, 1, 1, 2, "exit", 1, 12_000_000)
	b.Destination = "static.figma.com"
	putStoredEvents(t, dir, a)
	putStoredEvents(t, dir, b)
	before, err := Query(dir, Filter{IncludeEvents: true}, at)
	if err != nil {
		t.Fatal(err)
	}
	if len(before.TrafficGaps) != 0 || len(before.Events) != 2 {
		t.Fatal("baseline batch is incomplete")
	}
	if _, err := MaintainStorage(dir, at.Add(11*time.Minute)); err != nil {
		t.Fatal(err)
	}
	paths, _ := filepath.Glob(filepath.Join(dir, "bounded", "details", "*.db"))
	if len(paths) != 0 {
		t.Fatal("retired physical segments remain")
	}
	r, err := Query(dir, Filter{}, at.Add(11*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if len(r.SummaryTrafficGaps) != 0 || len(r.MinuteSummaries) != 1 {
		t.Fatalf("split batch lost or false gap: %+v", r)
	}
	row := r.MinuteSummaries[0]
	if row.Download != 200_000_000 || row.PeakDownloadRate != 20_000_000 || row.ObservedDuration != "10s" {
		t.Fatalf("host maxima or durations were added incorrectly: %+v", row)
	}
	if _, err := MaintainStorage(dir, at.Add(25*time.Hour)); err != nil {
		t.Fatal(err)
	}
	files, _ := filepath.Glob(filepath.Join(dir, "bounded", "summaries", "*", "*.json.gz"))
	if len(files) != 0 {
		t.Fatal("expired summary did not release its physical file")
	}
	putStoredEvents(t, dir, a, b)
	r, err = Query(dir, Filter{IncludeEvents: true}, at.Add(25*time.Hour))
	if err != nil || len(r.Events) != 0 || len(r.MinuteSummaries) != 0 {
		t.Fatal("expired detail revived after restart/replay", err)
	}
}

func TestMigrationFailureKeepsLegacyAndCanRetry(t *testing.T) {
	dir := t.TempDir()
	now := timestamp(t, "2026-12-09T10:20:00+08:00")
	putStoredEvents(t, dir, storedTraffic(t, now.Add(-time.Minute), 1, 0, 1, "exit", 1, 1000))
	path := filepath.Join(dir, "observations.db")
	before, _ := os.ReadFile(path)
	policy := StoragePolicy{SchemaVersion: 1, NormalBudget: 4096}
	if err := WriteStoragePolicy(dir, policy); err != nil {
		t.Fatal(err)
	}
	if err := PrepareStorage(dir, now); err == nil {
		t.Fatal("migration exceeded storage budget")
	}
	after, _ := os.ReadFile(path)
	if !reflect.DeepEqual(before, after) {
		t.Fatal("failed migration modified legacy source")
	}
	if _, err := os.Stat(filepath.Join(dir, "storage-layout.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("failed migration was published")
	}
	policy.NormalBudget = DefaultStorageBudget
	if err := WriteStoragePolicy(dir, policy); err != nil {
		t.Fatal(err)
	}
	if err := PrepareStorage(dir, now); err != nil {
		t.Fatal(err)
	}
	r, err := Query(dir, Filter{IncludeEvents: true}, now)
	if err != nil || len(r.Events) != 1 {
		t.Fatalf("retry lost/duplicated events: %+v %v", r.Events, err)
	}
}

func TestStoragePolicyDefaultAndDeveloperPersistence(t *testing.T) {
	dir := t.TempDir()
	p, err := ReadStoragePolicy(dir)
	if err != nil || p.DeveloperRaw || p.Budget() != 64<<20 {
		t.Fatalf("default: %+v %v", p, err)
	}
	p.DeveloperRaw = true
	if err := WriteStoragePolicy(dir, p); err != nil {
		t.Fatal(err)
	}
	p, err = ReadStoragePolicy(dir)
	if err != nil || !p.DeveloperRaw || p.Budget() != 15<<30 {
		t.Fatalf("developer readback: %+v %v", p, err)
	}
	if p.StateBudget()+p.DetailBudget()+p.SummaryBudget()+p.ArchiveBudget() != p.Budget() {
		t.Fatal("tier reservations exceed total")
	}
	if err := os.WriteFile(filepath.Join(dir, "storage-policy.json"), []byte(`{"schema_version":999}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadStoragePolicy(dir); err == nil || !strings.Contains(err.Error(), "invalid") {
		t.Fatal("invalid policy silently used defaults")
	}
}

func TestRetainedStoragePlateausAcrossDays(t *testing.T) {
	dir := t.TempDir()
	at := timestamp(t, "2026-12-09T10:00:30+08:00")
	if err := PrepareStorage(dir, at); err != nil {
		t.Fatal(err)
	}
	var middle, final int64
	for i := 0; i < 150; i++ {
		now := at.Add(time.Duration(i) * 30 * time.Minute)
		status, err := MaintainStorage(dir, now)
		if err != nil {
			t.Fatal(err)
		}
		putStoredEvents(t, dir, storedTraffic(t, now, uint64(i+1), 0, 1, "exit", uint64(i+1), 1000))
		used, err := storageBytes(dir)
		if err != nil {
			t.Fatal(err)
		}
		if used >= DefaultStorageBudget {
			t.Fatalf("capacity exceeded at poll %d: %d", i, used)
		}
		if i == 75 {
			middle = used
		}
		final = used
		if status.StateBytes > DefaultStorageBudget/16 {
			t.Fatal("catalog grew outside its reservation")
		}
	}
	// Both observations are beyond the one-day horizon. Allow one segment and
	// catalog page rotation, while rejecting growth proportional to run length.
	if final > middle+128<<10 {
		t.Fatalf("retained state kept growing: middle=%d final=%d", middle, final)
	}
}

func TestCapacityFailureDoesNotCommitPartialIngestion(t *testing.T) {
	dir := t.TempDir()
	now := timestamp(t, "2026-12-09T10:00:30+08:00")
	if err := PrepareStorage(dir, now); err != nil {
		t.Fatal(err)
	}
	putStoredEvents(t, dir, storedTraffic(t, now, 1, 0, 1, "exit", 1, 1000))
	before, err := Query(dir, Filter{IncludeEvents: true}, now)
	if err != nil {
		t.Fatal(err)
	}
	p, _ := ReadStoragePolicy(dir)
	p.NormalBudget = 128 << 10
	if err := WriteStoragePolicy(dir, p); err != nil {
		t.Fatal(err)
	}
	err = withStore(dir, true, func(s *store) error {
		_, err := s.append([]Event{storedTraffic(t, now, 2, 0, 1, "exit", 2, 1000)}, &cursor{Path: "uncommitted-source", Offset: 123})
		return err
	})
	if err == nil {
		t.Fatal("capacity failure not reported")
	}
	after, err := Query(dir, Filter{IncludeEvents: true}, now)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before.Events, after.Events) {
		t.Fatal("capacity failure changed previously committed events")
	}
	if err := withStore(dir, false, func(s *store) error {
		offset, err := s.offset("uncommitted-source")
		if offset != 0 {
			t.Fatal("failed ingestion advanced source cursor")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func TestSummaryUsesWindowTimeAcrossPackagingBoundary(t *testing.T) {
	dir := t.TempDir()
	at := timestamp(t, "2026-12-09T10:01:04+08:00")
	if err := PrepareStorage(dir, at); err != nil {
		t.Fatal(err)
	}
	putStoredEvents(t, dir, storedTraffic(t, at, 1, 0, 1, "exit", 1, 1000))
	now := at.Add(11 * time.Minute)
	if _, err := MaintainStorage(dir, now); err != nil {
		t.Fatal(err)
	}
	r, err := Query(dir, Filter{Since: at.Add(-time.Minute).Truncate(time.Minute), Until: at.Truncate(time.Minute)}, now)
	if err != nil || len(r.MinuteSummaries) != 1 || r.MinuteSummaries[0].Download != 5000 {
		t.Fatalf("packaging timestamp hid preceding sample minute: %+v %v", r.MinuteSummaries, err)
	}
}

func TestCatalogCompactionKeepsLiveEngineInSync(t *testing.T) {
	for _, tc := range []struct {
		name         string
		developerRaw bool
		fallback     bool
	}{
		{name: "state reservation"},
		{name: "unused tier retry", fallback: true},
		{name: "developer mode retry", developerRaw: true, fallback: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testCatalogCompactionKeepsLiveEngineInSync(t, tc.developerRaw, tc.fallback)
		})
	}
}

func testCatalogCompactionKeepsLiveEngineInSync(t *testing.T, developerRaw, fallback bool) {
	t.Helper()
	dir := t.TempDir()
	now := timestamp(t, "2026-12-09T10:01:04+08:00")
	if err := PrepareStorage(dir, now); err != nil {
		t.Fatal(err)
	}
	p, _ := ReadStoragePolicy(dir)
	p.DeveloperRaw = developerRaw
	if err := WriteStoragePolicy(dir, p); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(dir, "source.jsonl")
	if err := os.WriteFile(source, []byte("retained source"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := withStore(dir, true, func(s *store) error {
		_, err := s.append([]Event{storedTraffic(t, now, 1, 0, 1, "exit", 1, 1000)}, &cursor{Path: source, Offset: 7})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	evidence, err := Query(dir, Filter{IncludeEvents: true}, now)
	if err != nil {
		t.Fatal(err)
	}
	engine := new(AdviceEngine)
	before, err := engine.Update(dir, now)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "bounded", "state.db")
	// A valid preallocated bbolt file models free pages left by prior traffic.
	size := p.StateBudget()/2 + 4096
	if fallback {
		// Ingestion's existing headroom still fits, but a second catalog no
		// longer fits the state reservation. Maintenance must recover itself.
		size = p.StateBudget() - 128<<10
	}
	if err := os.Truncate(path, size); err != nil {
		t.Fatal(err)
	}
	oldInfo, _ := os.Stat(path)
	status, err := MaintainStorage(dir, now)
	if err != nil {
		t.Fatal(err)
	}
	compaction := status.CatalogCompaction
	if compaction == nil || compaction.CompactedBytes > p.StateBudget() {
		t.Fatalf("missing or oversized catalog result: %+v", compaction)
	}
	if fallback {
		if compaction.State != "recovered" || compaction.Attempts != 2 || compaction.Strategy != "unused_detail_summary_capacity" || !strings.Contains(compaction.InitialError, "insufficient observation state capacity for catalog compaction") {
			t.Fatalf("fallback did not preserve its original cause: %+v", compaction)
		}
		if compaction.WorkspaceBudgetBytes+status.DetailBytes+status.SummaryBytes+p.ArchiveBudget() > p.Budget() {
			t.Fatal("retry borrowed the archive reservation or exceeded total capacity")
		}
	} else if compaction.State != "compacted" || compaction.Attempts != 1 || compaction.InitialError != "" {
		t.Fatalf("ordinary compaction unexpectedly fell back: %+v", compaction)
	}
	newInfo, _ := os.Stat(path)
	if newInfo.Size() >= oldInfo.Size() {
		t.Fatal("catalog compaction did not release disk space")
	}
	retained, err := Query(dir, Filter{IncludeEvents: true}, now)
	if err != nil || !reflect.DeepEqual(evidence.Events, retained.Events) {
		t.Fatalf("compaction changed observation evidence: %v", err)
	}
	if err := withStore(dir, false, func(s *store) error {
		offset, err := s.offset(source)
		if offset != 7 {
			t.Fatalf("compaction changed source cursor to %d", offset)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	diagnostic, err := os.ReadFile(filepath.Join(dir, "catalog-compaction-status.json"))
	if err != nil {
		t.Fatal(err)
	}
	var persisted CatalogCompactionStatus
	if err := json.Unmarshal(diagnostic, &persisted); err != nil || !reflect.DeepEqual(*compaction, persisted) {
		t.Fatalf("compaction diagnostic not persisted: %+v %v", persisted, err)
	}
	if _, err := MaintainStorage(dir, now); err != nil {
		t.Fatal(err)
	}
	later, _ := os.ReadFile(filepath.Join(dir, "catalog-compaction-status.json"))
	if string(later) != string(diagnostic) {
		t.Fatal("a poll without compaction erased the retry diagnostic")
	}
	after, err := engine.Update(dir, now)
	if err != nil || !reflect.DeepEqual(before.Rows, after.Rows) {
		t.Fatalf("compaction changed live advice: %v", err)
	}
	putStoredEvents(t, dir, storedTraffic(t, now.Add(time.Second), 2, 0, 1, "exit", 2, 2000))
	incremental, err := engine.Update(dir, now.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	fresh, err := new(AdviceEngine).Update(dir, now.Add(time.Second))
	if err != nil || !reflect.DeepEqual(incremental.Rows, fresh.Rows) {
		t.Fatalf("transaction reset hid new data: %v", err)
	}
}

func TestCatalogCompactionFailurePreservesSourceAndCanRetry(t *testing.T) {
	for _, tc := range []struct {
		name         string
		capacity     bool
		fillTiers    bool
		developerRaw bool
		attempts     int
	}{
		{name: "no spare tier capacity", capacity: true, fillTiers: true, attempts: 1},
		{name: "developer archive remains reserved", capacity: true, fillTiers: true, developerRaw: true, attempts: 1},
		{name: "retry write failure", capacity: true, attempts: 2},
		{name: "noncapacity error is not retried", attempts: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			now := timestamp(t, "2026-12-09T10:01:04+08:00")
			if err := PrepareStorage(dir, now); err != nil {
				t.Fatal(err)
			}
			p, _ := ReadStoragePolicy(dir)
			p.DeveloperRaw = tc.developerRaw
			if err := WriteStoragePolicy(dir, p); err != nil {
				t.Fatal(err)
			}
			source := filepath.Join(dir, "source.jsonl")
			if err := os.WriteFile(source, []byte("retained source"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := withStore(dir, true, func(s *store) error {
				_, err := s.append([]Event{storedTraffic(t, now, 1, 0, 1, "exit", 1, 1000)}, &cursor{Path: source, Offset: 7})
				return err
			}); err != nil {
				t.Fatal(err)
			}
			root := filepath.Join(dir, "bounded")
			path := filepath.Join(root, "state.db")
			size := p.StateBudget()/2 + 4096
			if tc.capacity {
				size = p.StateBudget() - 128<<10
			}
			if err := os.Truncate(path, size); err != nil {
				t.Fatal(err)
			}
			var blockers []string
			if tc.fillTiers {
				for tier, budget := range map[string]int64{"details": p.DetailBudget(), "summaries": p.SummaryBudget()} {
					tierDir := filepath.Join(root, tier)
					if err := os.MkdirAll(tierDir, 0700); err != nil {
						t.Fatal(err)
					}
					blocker := filepath.Join(tierDir, ".occupied")
					if tier == "summaries" {
						if err := os.Mkdir(filepath.Join(tierDir, "occupied-hour"), 0700); err != nil {
							t.Fatal(err)
						}
						blocker = filepath.Join(tierDir, "occupied-hour", ".occupied")
					}
					used, err := storageBytes(tierDir)
					if err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(blocker, nil, 0600); err != nil {
						t.Fatal(err)
					}
					if err := os.Truncate(blocker, budget-used); err != nil {
						t.Fatal(err)
					}
					blockers = append(blockers, blocker)
				}
			} else {
				// A nonempty directory makes creation fail on every test platform,
				// without relying on permission checks that root can bypass.
				blocker := filepath.Join(root, ".state-compact.db")
				if err := os.Mkdir(blocker, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(blocker, "occupied"), nil, 0600); err != nil {
					t.Fatal(err)
				}
				blockers = append(blockers, blocker)
			}
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			unlock, err := lockStore(dir, true)
			if err != nil {
				t.Fatal(err)
			}
			status, compactErr := compactState(root, p)
			unlock()
			if compactErr == nil || status == nil || status.State != "failed" || status.Attempts != tc.attempts || status.InitialError == "" {
				t.Fatalf("failure hidden or retried incorrectly: %+v %v", status, compactErr)
			}
			var capacity *catalogWorkspaceError
			if errors.As(compactErr, &capacity) != tc.capacity {
				t.Fatalf("original error classification lost: %v", compactErr)
			}
			after, _ := os.ReadFile(path)
			if !reflect.DeepEqual(before, after) {
				t.Fatal("failed compaction changed the original catalog")
			}
			if result, err := MaintainStorage(dir, now); err == nil || result.CatalogCompaction == nil {
				t.Fatalf("maintenance did not report the compaction failure: %+v %v", result, err)
			}
			data, err := os.ReadFile(filepath.Join(dir, "catalog-compaction-status.json"))
			if err != nil {
				t.Fatal(err)
			}
			var persisted CatalogCompactionStatus
			if err := json.Unmarshal(data, &persisted); err != nil || persisted.State != "failed" || persisted.Attempts != tc.attempts || persisted.InitialError == "" {
				t.Fatalf("failure diagnostics missing: %+v %v", persisted, err)
			}
			for _, blocker := range blockers {
				if err := os.RemoveAll(blocker); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := MaintainStorage(dir, now); err != nil {
				t.Fatal("could not resume after capacity/write failure was resolved:", err)
			}
			r, err := Query(dir, Filter{IncludeEvents: true}, now)
			if err != nil || len(r.Events) != 1 {
				t.Fatalf("retry lost/duplicated committed evidence: %+v %v", r.Events, err)
			}
			if err := withStore(dir, false, func(s *store) error {
				offset, err := s.offset(source)
				if offset != 7 {
					t.Fatalf("retry changed source cursor to %d", offset)
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestCatalogCompactionRequiresFinalCatalogToFitStateBudget(t *testing.T) {
	dir := t.TempDir()
	now := timestamp(t, "2026-12-09T10:01:04+08:00")
	if err := PrepareStorage(dir, now); err != nil {
		t.Fatal(err)
	}
	putStoredEvents(t, dir, storedTraffic(t, now, 1, 0, 1, "exit", 1, 1000))
	root := filepath.Join(dir, "bounded")
	path := filepath.Join(root, "state.db")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	unlock, err := lockStore(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	_, compactErr := compactStateAttempt(root, 4096, DefaultStorageBudget)
	unlock()
	if compactErr == nil || !strings.Contains(compactErr.Error(), "compacted observation catalog exceeds state capacity") {
		t.Fatalf("temporary headroom bypassed the final state budget: %v", compactErr)
	}
	after, _ := os.ReadFile(path)
	if !reflect.DeepEqual(before, after) {
		t.Fatal("oversized compaction replaced the original catalog")
	}
	if _, err := os.Stat(filepath.Join(root, ".state-compact.db")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed compaction left a temporary file: %v", err)
	}
}
