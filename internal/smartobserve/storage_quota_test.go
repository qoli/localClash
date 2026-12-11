package smartobserve

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestStorageTierBudgetsUseDeveloperCapacity(t *testing.T) {
	for _, tc := range []struct {
		raw                             bool
		state, detail, summary, archive int64
	}{
		{false, 4 << 20, 24 << 20, 32 << 20, 4 << 20},
		{true, 64 << 20, 384 << 20, 512 << 20, 14400 << 20},
	} {
		p := StoragePolicy{SchemaVersion: 1, DeveloperRaw: tc.raw, NormalBudget: DefaultStorageBudget}
		if p.StateBudget() != tc.state || p.DetailBudget() != tc.detail || p.SummaryBudget() != tc.summary || p.ArchiveBudget() != tc.archive {
			t.Fatalf("raw=%v: state=%d detail=%d summary=%d archive=%d", tc.raw, p.StateBudget(), p.DetailBudget(), p.SummaryBudget(), p.ArchiveBudget())
		}
		if p.StateBudget()+p.DetailBudget()+p.SummaryBudget()+p.ArchiveBudget() != p.Budget() {
			t.Fatal("reservations no longer sum to the total")
		}
	}
	// Old persisted policy documents need neither migration nor rewriting.
	dir := t.TempDir()
	raw := []byte(`{"schema_version":1,"developer_raw":true,"normal_budget_bytes":67108864}`)
	path := filepath.Join(dir, "storage-policy.json")
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	p, err := ReadStoragePolicy(dir)
	if err != nil || p.SummaryBudget() != 512<<20 {
		t.Fatal(p, err)
	}
	after, _ := os.ReadFile(path)
	if !bytes.Equal(raw, after) {
		t.Fatal("reading the new allocation rewrote user settings")
	}
	p.NormalBudget = int64(^uint64(0) >> 1)
	if p.SummaryBudget() != 512<<20 || p.ArchiveBudget() <= 0 {
		t.Fatal("large normal budget overflowed developer allocation")
	}
}

func summaryPath(root string, at time.Time) string {
	m := at.UTC().Truncate(time.Minute)
	return filepath.Join(root, "summaries", m.Format("20060102T15Z"), m.Format("20060102T1504Z")+".json.gz")
}

// Keep the old summary a valid gzip/JSON document while filling its allocated
// filesystem blocks. Trailing JSON whitespace carries no additional events.
func padSummaryCharge(t *testing.T, path string, target int64) {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	z, err := gzip.NewReader(f)
	if err != nil {
		f.Close()
		t.Fatal(err)
	}
	data, err := io.ReadAll(z)
	z.Close()
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	padding := target - int64(len(data)) - 128
	for attempt := 0; attempt < 5; attempt++ {
		var b bytes.Buffer
		writer, err := gzip.NewWriterLevel(&b, gzip.NoCompression)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = writer.Write(data); err != nil {
			t.Fatal(err)
		}
		if padding < 0 {
			t.Fatal("fixture target too small")
		}
		if _, err = writer.Write(bytes.Repeat([]byte(" "), int(padding))); err != nil {
			t.Fatal(err)
		}
		if err = writer.Close(); err != nil {
			t.Fatal(err)
		}
		if storageCharge(int64(b.Len())) == target {
			if err := os.WriteFile(path, b.Bytes(), 0600); err != nil {
				t.Fatal(err)
			}
			return
		}
		padding += target - 1 - int64(b.Len())
	}
	t.Fatal("could not construct a valid full-quota summary")
}

type quotaScenario struct {
	dir, root, expired, unexpired, source string
	policy                                StoragePolicy
	now                                   time.Time
	pending, active                       Event
	unexpiredBytes, sourceBytes           []byte
}

func makeQuotaScenario(t *testing.T, clock ...time.Time) quotaScenario {
	t.Helper()
	x := quotaScenario{dir: t.TempDir(), now: timestamp(t, "2026-12-11T13:00:30+08:00")}
	if len(clock) > 0 {
		x.now = clock[0]
	}
	x.root = filepath.Join(x.dir, "bounded")
	x.policy = StoragePolicy{SchemaVersion: 1, NormalBudget: 8 << 20}
	if err := WriteStoragePolicy(x.dir, x.policy); err != nil {
		t.Fatal(err)
	}
	setup := x.now.Add(-15 * time.Minute)
	expired := storedTraffic(t, x.now.Add(-24*time.Hour-2*time.Minute), 1, 0, 1, "old", 1, 1000)
	unexpired := storedTraffic(t, x.now.Add(-2*time.Hour), 2, 0, 1, "historical", 2, 2000)
	putStoredEvents(t, x.dir, expired, unexpired)
	if err := PrepareStorage(x.dir, setup); err != nil {
		t.Fatal(err)
	}
	if _, err := MaintainStorage(x.dir, setup); err != nil {
		t.Fatal(err)
	}
	x.expired, x.unexpired = summaryPath(x.root, expired.At), summaryPath(x.root, unexpired.At)
	used, err := storageBytes(filepath.Join(x.root, "summaries"))
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(x.expired)
	if err != nil {
		t.Fatal(err)
	}
	padSummaryCharge(t, x.expired, storageCharge(info.Size())+x.policy.SummaryBudget()-used)
	used, err = storageBytes(filepath.Join(x.root, "summaries"))
	if err != nil || used != x.policy.SummaryBudget() {
		t.Fatal("fixture not exactly full", used, err)
	}
	x.pending = storedTraffic(t, x.now.Add(-14*time.Minute), 3, 0, 1, "pending", 3, 3000)
	x.active = storedTraffic(t, x.now.Add(-4*time.Minute), 4, 0, 1, "active", 4, 4000)
	x.source = filepath.Join(x.dir, "retained-source.jsonl")
	x.sourceBytes = []byte("unchanged original source data\n")
	if err := os.WriteFile(x.source, x.sourceBytes, 0600); err != nil {
		t.Fatal(err)
	}
	if err := withStore(x.dir, true, func(s *store) error {
		_, err := s.append([]Event{x.pending, x.active}, &cursor{Path: x.source, Offset: 17})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	x.unexpiredBytes, err = os.ReadFile(x.unexpired)
	if err != nil {
		t.Fatal(err)
	}
	return x
}

func assertQuotaSourcePreserved(t *testing.T, x quotaScenario) {
	t.Helper()
	after, err := os.ReadFile(x.unexpired)
	if err != nil || !bytes.Equal(x.unexpiredBytes, after) {
		t.Fatal("unexpired summary changed", err)
	}
	after, err = os.ReadFile(x.source)
	if err != nil || !bytes.Equal(x.sourceBytes, after) {
		t.Fatal("archive input changed", err)
	}
	if err := withStoreFile(x.root, "state.db", false, func(s *store) error {
		offset, err := s.offset(x.source)
		if err == nil && offset != 17 {
			t.Fatal("maintenance advanced an ingestion cursor", offset)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func TestFullSummaryTierReclaimsExpiredBeforeCreatingReplacement(t *testing.T) {
	x := makeQuotaScenario(t)
	if _, err := MaintainStorage(x.dir, x.now); err != nil {
		t.Fatal("expired data did not free the full tier before rollup", err)
	}
	if _, err := os.Stat(x.expired); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("expired summary still consumes reservation", err)
	}
	assertQuotaSourcePreserved(t, x)
	q, err := Query(x.dir, Filter{IncludeEvents: true}, x.now)
	if err != nil {
		t.Fatal(err)
	}
	if len(q.MinuteSummaries) != 2 || len(q.Events) != 1 || q.Events[0].ID != x.active.ID {
		t.Fatal("lost or duplicated retained evidence", q.MinuteSummaries, q.Events)
	}
	before := q.MinuteSummaries
	if _, err := MaintainStorage(x.dir, x.now); err != nil {
		t.Fatal(err)
	}
	q, err = Query(x.dir, Filter{IncludeEvents: true}, x.now)
	if err != nil || !reflect.DeepEqual(before, q.MinuteSummaries) {
		t.Fatal("repeat maintenance counted a minute twice", err)
	}
}

func TestSummaryQuotaPreservesUnexpiredDataUntilCapacityReturns(t *testing.T) {
	x := makeQuotaScenario(t)
	beforeExpiry := x.now.Add(-3 * time.Minute)
	_, err := MaintainStorage(x.dir, beforeExpiry)
	if !isStorageCapacityError(err) || !strings.Contains(err.Error(), "new file reservation") {
		t.Fatal("genuine full tier did not report its reservation", err)
	}
	if _, err := os.Stat(x.expired); err != nil {
		t.Fatal("still-unexpired summary was evicted to make room", err)
	}
	assertQuotaSourcePreserved(t, x)
	// Model an operator restoring capacity, without changing event timestamps
	// or discarding evidence. The exact same pending detail must now fold.
	x.policy.DeveloperRaw = true
	if err := WriteStoragePolicy(x.dir, x.policy); err != nil {
		t.Fatal(err)
	}
	if _, err := MaintainStorage(x.dir, beforeExpiry); err != nil {
		t.Fatal("same evidence could not resume with restored capacity", err)
	}
	if _, err := os.Stat(x.expired); err != nil {
		t.Fatal("resuming discarded still-unexpired evidence", err)
	}
	assertQuotaSourcePreserved(t, x)
}

func TestSummaryQuotaRetryResumesRealIngestionAndOriginalCursor(t *testing.T) {
	now := time.Now().UTC()
	x := makeQuotaScenario(t, now.Add(3*time.Minute))
	archive := t.TempDir()
	event := storedTraffic(t, now, 5, 0, 1, "new", 5, 5000)
	body, err := json.Marshal(event)
	if err != nil {
		t.Fatal(err)
	}
	path := writeArchive(t, archive, "mihomo-"+now.Format("20060102T1504Z")+"-quota.jsonl", map[string]any{"kind": "log", "received_at": now, "message": TrafficPrefix + string(body)})
	source, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done, polled := make(chan error, 1), make(chan struct{}, 1)
	go func() {
		done <- RunWithPollHook(ctx, x.dir, archive, 2*time.Millisecond, func() {
			select {
			case polled <- struct{}{}:
			default:
			}
		})
	}()
	t.Cleanup(func() { cancel() })
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	check := time.NewTicker(5 * time.Millisecond)
	defer check.Stop()
	waiting := false
	for !waiting {
		select {
		case err := <-done:
			t.Fatal("poller exited instead of retaining source", err)
		case <-polled:
			t.Fatal("full summary tier reported a successful poll")
		case <-deadline.C:
			t.Fatal("poller never reached summary capacity retry")
		case <-check.C:
			raw, err := os.ReadFile(filepath.Join(x.dir, "storage-retry-ingestion.json"))
			var status StorageRetryStatus
			if err == nil && json.Unmarshal(raw, &status) == nil {
				waiting = status.State == "waiting_capacity" && status.Attempts >= 8
			}
		}
	}
	if err := withStore(x.dir, false, func(s *store) error {
		offset, err := s.offset(path)
		if offset != 0 {
			t.Fatal("failed ingestion advanced the source cursor", offset)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	assertQuotaSourcePreserved(t, x)
	x.policy.DeveloperRaw = true
	if err := WriteStoragePolicy(x.dir, x.policy); err != nil {
		t.Fatal(err)
	}
	select {
	case <-polled:
	case err := <-done:
		t.Fatal("poller failed after capacity returned", err)
	case <-time.After(5 * time.Second):
		t.Fatal("poller did not resume original source")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	status := readRetryStatus(t, x.dir, "ingestion")
	if status.State != "recovered" || status.Attempts < 9 || !strings.Contains(status.InitialError, "summary capacity exhausted") {
		t.Fatal("recovery lost original capacity evidence", status)
	}
	q, err := Query(x.dir, Filter{IncludeEvents: true}, now.Add(time.Second))
	if err != nil || len(q.Events) != 2 {
		t.Fatal("recovery lost or duplicated active evidence", len(q.Events), err)
	}
	if err := withStore(x.dir, false, func(s *store) error {
		offset, err := s.offset(path)
		if offset != int64(len(source)) {
			t.Fatal("successful ingestion did not commit the original source", offset)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(source, after) {
		t.Fatal("recovery rewrote archive source", err)
	}
	assertQuotaSourcePreserved(t, x)
}

func TestSummaryExpirationSurvivesLaterRollupIOFailureAndRestart(t *testing.T) {
	x := makeQuotaScenario(t)
	var pendingFile string
	if err := withStoreFile(x.root, "state.db", false, func(s *store) error {
		return s.tx.Bucket(segmentBucket).ForEach(func(_, raw []byte) error {
			var seg detailSegment
			if err := json.Unmarshal(raw, &seg); err != nil {
				return err
			}
			if seg.Minute.Equal(x.pending.At.UTC().Truncate(time.Minute)) {
				pendingFile = filepath.Join(x.root, "details", seg.File)
			}
			return nil
		})
	}); err != nil {
		t.Fatal(err)
	}
	if pendingFile == "" {
		t.Fatal("missing pending detail")
	}
	// A directory where a catalogued immutable DB should be is a portable
	// I/O failure. Save its original bytes and restore the same file later.
	if err := os.Rename(pendingFile, pendingFile+".saved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(pendingFile, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := MaintainStorage(x.dir, x.now); err == nil || isStorageCapacityError(err) {
		t.Fatal("lost the real I/O failure", err)
	}
	if _, err := os.Stat(x.expired); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("failed rollup rolled back completed expiration", err)
	}
	assertQuotaSourcePreserved(t, x)
	if err := os.Remove(pendingFile); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(pendingFile+".saved", pendingFile); err != nil {
		t.Fatal(err)
	}
	if _, err := MaintainStorage(x.dir, x.now); err != nil {
		t.Fatal("restart could not resume original detail", err)
	}
	q, err := Query(x.dir, Filter{IncludeEvents: true}, x.now)
	if err != nil || len(q.MinuteSummaries) != 2 || len(q.Events) != 1 || q.Events[0].ID != x.active.ID {
		t.Fatal("recovery lost or duplicated evidence", err)
	}
	assertQuotaSourcePreserved(t, x)
}

func TestDeveloperReallocationKeepsExistingLayoutDataAndAdvice(t *testing.T) {
	dir := t.TempDir()
	now := timestamp(t, "2026-12-11T13:00:30+08:00")
	if err := PrepareStorage(dir, now); err != nil {
		t.Fatal(err)
	}
	events := []Event{storedTraffic(t, now.Add(-time.Minute), 1, 0, 1, "exit", 1, 1000)}
	putStoredEvents(t, dir, events...)
	old, err := Query(dir, Filter{IncludeEvents: true}, now)
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(dir, "bounded")
	hour := filepath.Join(root, "summaries", now.UTC().Format("20060102T15Z"))
	if err := os.MkdirAll(hour, 0700); err != nil {
		t.Fatal(err)
	}
	// Unknown files are not discarded to make a quota appear to fit.
	retained := filepath.Join(hour, "retained-debug-data")
	if err := os.WriteFile(retained, []byte("retained"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(retained, 32<<20); err != nil {
		t.Fatal(err)
	}
	p, err := ReadStoragePolicy(dir)
	if err != nil {
		t.Fatal(err)
	}
	p.DeveloperRaw = true
	if err := WriteStoragePolicy(dir, p); err != nil {
		t.Fatal(err)
	}
	status, err := MaintainStorage(dir, now)
	if err != nil {
		t.Fatal(err)
	}
	if status.SummaryBudgetBytes != 512<<20 || status.BudgetBytes != 15<<30 {
		t.Fatal("status hides tier allocations", status)
	}
	after, err := Query(dir, Filter{IncludeEvents: true}, now)
	if err != nil || !reflect.DeepEqual(old.Events, after.Events) {
		t.Fatal("reallocation changed existing events", err)
	}
	info, err := os.Stat(retained)
	if err != nil || info.Size() != 32<<20 {
		t.Fatal("reallocation discarded existing data", err)
	}
	policy, err := os.ReadFile(filepath.Join(dir, "storage-policy.json"))
	if err != nil || !strings.Contains(string(policy), `"developer_raw": true`) {
		t.Fatal("mode changed", err)
	}
}
