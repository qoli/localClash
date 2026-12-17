package smartobserve

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"
	"localclash/internal/logarchive"
)

func TestRetirementConsumesUnpolledExpiredEvidence(t *testing.T) {
	archive, dir := t.TempDir(), t.TempDir()
	now := time.Now().UTC()
	old := now.Add(-49 * time.Hour)
	path := writeArchive(t, archive, "mihomo-"+old.Format("20060102T1504Z")+"-old.jsonl", map[string]any{
		"received_at": old, "kind": "log", "message": payload(old.Format(time.RFC3339Nano), "first_write", "expired-raw"),
	})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := logarchive.RunWithObserver(ctx, "unused.yaml", archive, func(path string) error {
		_, err := CollectSegment(dir, path, now)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expired source still exists: %v", err)
	}
	r, err := Query(dir, Filter{IncludeEvents: true}, now)
	if err != nil || len(r.Events) != 1 || r.Events[0].FlowID != "expired-raw" || !r.Events[0].At.Equal(old) || !r.Events[0].ReceivedAt.Equal(old) {
		t.Fatalf("retired evidence not committed unchanged: %+v %v", r, err)
	}
	if r.LastPoll != nil {
		t.Fatal("retiring one segment claimed a complete archive poll")
	}
	if _, err := Collect(dir, archive, now); err != nil {
		t.Fatal(err)
	}
	r, err = Query(dir, Filter{IncludeEvents: true}, now)
	if err != nil || len(r.Rows) != 1 || *r.Rows[0].ObservedSentFlows != 1 {
		t.Fatalf("repeat duplicated retired evidence: %+v %v", r, err)
	}
}

func TestRetirementPreservesIncompleteSourceAndCursor(t *testing.T) {
	archive, dir := t.TempDir(), t.TempDir()
	now := time.Now().UTC()
	old := now.Add(-49 * time.Hour)
	path := writeArchive(t, archive, "mihomo-"+old.Format("20060102T1504Z")+"-old.jsonl", map[string]any{
		"received_at": old, "kind": "log", "message": payload(old.Format(time.RFC3339Nano), "first_write", "committed"),
	})
	if _, err := Collect(dir, archive, now); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(path)
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"received_at":`); err != nil {
		t.Fatal(err)
	}
	f.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err = logarchive.RunWithObserver(ctx, "unused.yaml", archive, func(path string) error {
		_, err := CollectSegment(dir, path, now.Add(time.Minute))
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "incomplete tail") {
		t.Fatalf("incomplete evidence was retired: %v", err)
	}
	after, err := os.ReadFile(path)
	if err != nil || string(after) != string(before)+`{"received_at":` {
		t.Fatalf("unconsumed source changed: %s %v", after, err)
	}
	if err := withStore(dir, false, func(s *store) error {
		offset, err := s.offset(path)
		if err != nil {
			return err
		}
		if offset != int64(len(before)) {
			t.Fatalf("cursor changed: %d", offset)
		}
		if !s.lastPoll.At.Equal(now) {
			t.Fatal("failed retirement refreshed poll")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestConsumedRetirementDoesNotWaitForReadOnlyQuery(t *testing.T) {
	archive, dir := t.TempDir(), t.TempDir()
	now := time.Now().UTC()
	old := now.Add(-49 * time.Hour)
	writeArchive(t, archive, "mihomo-"+old.Format("20060102T1504Z")+"-old.jsonl", map[string]any{
		"received_at": old, "kind": "log", "message": payload(old.Format(time.RFC3339Nano), "first_write", "already-durable"),
	})
	if _, err := Collect(dir, archive, now); err != nil {
		t.Fatal(err)
	}
	// The existing decimal offset format must suffice for the fast path. A
	// read-only query holds a shared database file lock in another handle.
	db, err := bolt.Open(filepath.Join(dir, "observations.db"), 0600, &bolt.Options{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	done := make(chan error, 1)
	go func() {
		done <- logarchive.RunWithObserver(ctx, "unused.yaml", archive, func(path string) error {
			_, err := CollectSegment(dir, path, now)
			return err
		})
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		db.Close()
		<-done
		t.Fatal("already-consumed retention tried to open a write transaction")
	}
}

func TestSegmentCollectionPreservesPollAndDeduplicates(t *testing.T) {
	archive, dir := t.TempDir(), t.TempDir()
	now := time.Now().UTC()
	path := writeArchive(t, archive, "mihomo-"+now.Format("20060102T1504Z")+"-current.jsonl", map[string]any{
		"received_at": now, "kind": "log", "message": payload(now.Format(time.RFC3339Nano), "first_write", "one"),
	})
	if _, err := Collect(dir, archive, now); err != nil {
		t.Fatal(err)
	}
	writeArchive(t, archive, filepath.Base(path), map[string]any{
		"received_at": now.Add(time.Second), "kind": "log", "message": payload(now.Add(time.Second).Format(time.RFC3339Nano), "first_write", "two"),
	})
	for i, want := range []int{1, 0} {
		if n, err := CollectSegment(dir, path, now.Add(time.Minute)); err != nil || n != want {
			t.Fatalf("read %d: %d %v", i, n, err)
		}
	}
	r, err := Query(dir, Filter{IncludeEvents: true}, now.Add(time.Minute))
	if err != nil || len(r.Events) != 2 || !r.LastPoll.At.Equal(now) {
		t.Fatalf("segment cursor or poll changed: %+v %v", r, err)
	}
}

func TestPollSkipsCompleteButRechecksOldSegments(t *testing.T) {
	dir, archive := t.TempDir(), t.TempDir()
	now := time.Now().UTC()
	name := "mihomo-" + now.Add(-time.Minute).Format("20060102T1504Z") + "-old.jsonl"
	add := func(id string) string {
		return writeArchive(t, archive, name, map[string]any{"kind": "log", "message": payload(now.Format(time.RFC3339Nano), "first_write", id), "received_at": now})
	}
	path := add("first")
	poll := func(want int) {
		t.Helper()
		n, err := Collect(dir, archive, now)
		if err != nil || n != want {
			t.Fatalf("poll %d want %d: %v", n, want, err)
		}
	}
	poll(1)
	poll(0)
	if err := withStore(dir, false, func(s *store) error {
		f, offset, err := openUnread(s, path)
		if f != nil {
			f.Close()
			t.Fatal("reopened completed segment")
		}
		if offset == 0 {
			t.Fatal("missing cursor")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	add("late")
	poll(1)
	poll(0)
	if err := os.Truncate(path, 0); err != nil {
		t.Fatal(err)
	}
	poll(1) // explicit truncation gap
	add("replaced")
	poll(1)
	if err := os.Mkdir(filepath.Join(archive, "mihomo-dir.jsonl"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := Collect(dir, archive, now); err == nil || !strings.Contains(err.Error(), "not regular") {
		t.Fatal("non-regular input skipped", err)
	}
}
