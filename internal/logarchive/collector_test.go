package logarchive

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

func TestCollectorBackpressureAndGracefulDrain(t *testing.T) {
	const count = 8192 // Exceeds the existing queue, without increasing its size.
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	accepted := make(chan struct{})
	done := make(chan error, 1)
	now := time.Now().UTC()
	go func() {
		done <- runCollector(ctx, dir, nil, func(ctx context.Context, emit func(Record)) {
			for i := 0; i < count; i++ {
				emit(Record{ReceivedAt: now, Kind: "log", Level: "debug", Message: fmt.Sprintf("burst-%d", i)})
			}
			close(accepted)
			<-ctx.Done()
		})
	}()
	select {
	case <-accepted:
	case err := <-done:
		t.Fatalf("collector stopped before receiving burst: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("burst stalled")
	}
	// Cancel as soon as the source hands over its final record, rather than
	// waiting for storage. Accepted records must survive shutdown unchanged.
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("collector did not drain")
	}
	seen := map[string]bool{}
	for _, r := range records(t, dir) {
		if r.Kind != "log" {
			if r.Reason == "collector_queue_overflow" {
				t.Fatal("collector dropped accepted records")
			}
			continue
		}
		if seen[r.Message] || !r.ReceivedAt.Equal(now) {
			t.Fatalf("duplicate or rewritten receipt time: %+v", r)
		}
		seen[r.Message] = true
	}
	if len(seen) != count {
		t.Fatalf("persisted %d of %d accepted records", len(seen), count)
	}
}

func TestCollectorWriteFailureUnblocksSource(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- runCollector(ctx, t.TempDir(), nil, func(ctx context.Context, emit func(Record)) {
			for ctx.Err() == nil {
				emit(Record{ReceivedAt: time.Now().UTC(), Kind: "log", Message: strings.Repeat("x", 33<<10)})
			}
		})
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "exceeds 32 KiB") {
			t.Fatalf("storage error=%v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("storage failure left a blocked source goroutine")
	}
}

func TestRetentionConsumesAndWaitsForReaders(t *testing.T) {
	dir := t.TempDir()
	consumed := make(chan struct{})
	a, err := openObservedArchive(dir, time.Now(), func(path string) error {
		if data, err := os.ReadFile(path); err != nil || !strings.Contains(string(data), "preserved") {
			return fmt.Errorf("unreadable retiring data: %s %v", data, err)
		}
		close(consumed)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer a.close()
	if err := a.append(Record{ReceivedAt: time.Now(), Kind: "log", Message: "preserved"}); err != nil {
		t.Fatal(err)
	}
	path := a.segments[0].path
	release, err := RetainSegments(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if release != nil {
			release()
		}
	}()
	done := make(chan error, 1)
	go func() { done <- a.removeFirst() }()
	select {
	case <-consumed:
	case <-time.After(time.Second):
		t.Fatal("retirement did not consume its closed segment")
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal("retention unlinked a pinned source")
	}
	release()
	release = nil
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("retirement did not resume")
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("retirement result: %v", err)
	}
}

func TestRetentionPreservesSourceOnObservationFailure(t *testing.T) {
	want := errors.New("observation storage failed")
	a, err := openObservedArchive(t.TempDir(), time.Now(), func(string) error { return want })
	if err != nil {
		t.Fatal(err)
	}
	defer a.close()
	if err := a.append(Record{ReceivedAt: time.Now(), Kind: "log", Message: "keep"}); err != nil {
		t.Fatal(err)
	}
	path := a.segments[0].path
	if err := a.removeFirst(); !errors.Is(err, want) {
		t.Fatalf("error=%v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(data), "keep") {
		t.Fatalf("source lost: %s %v", data, err)
	}
}

func TestCapacityRetirementConsumesEveryEvictedRecord(t *testing.T) {
	dir := t.TempDir()
	now := time.Now().UTC()
	seen := map[string]bool{}
	a, err := openObservedArchive(dir, now, func(path string) error {
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		var r Record
		if err := json.Unmarshal(bytes.TrimSpace(data), &r); err != nil {
			return err
		}
		seen[r.Message] = true
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer a.close()
	a.budget = 8192
	for i := 0; i < 10; i++ {
		if err := a.append(Record{ReceivedAt: now.Add(time.Duration(i) * time.Minute), Kind: "log", Message: fmt.Sprintf("capacity-%d", i)}); err != nil {
			t.Fatal(err)
		}
	}
	for _, r := range records(t, dir) {
		seen[r.Message] = true
	}
	if len(seen) != 10 || a.evicted == 0 || a.used() > a.budget {
		t.Fatalf("retirement lost data: retained+consumed=%d evicted=%d bytes=%d", len(seen), a.evicted, a.used())
	}
}

func TestStartupExpiryConsumesOldSegments(t *testing.T) {
	dir := t.TempDir()
	now := time.Now().UTC()
	a, err := openArchive(dir, now.Add(-49*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if err := a.append(Record{ReceivedAt: now.Add(-49 * time.Hour), Kind: "log", Message: "old"}); err != nil {
		t.Fatal(err)
	}
	path := a.segments[0].path
	if err := a.close(); err != nil {
		t.Fatal(err)
	}
	called := false
	a, err = openObservedArchive(dir, now, func(p string) error {
		called = true
		_, err := os.ReadFile(p)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	defer a.close()
	if !called {
		t.Fatal("startup removed an unconsumed segment")
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expired segment: %v", err)
	}
}

func TestBatchFlushesAcrossSegmentsAndReopen(t *testing.T) {
	dir := t.TempDir()
	now := time.Now().UTC()
	a, err := openArchive(dir, now)
	if err != nil {
		t.Fatal(err)
	}
	var batch []Record
	for i := 0; i < 100; i++ {
		batch = append(batch, Record{ReceivedAt: now.Add(time.Duration(i/50) * time.Minute), Kind: "log", Message: fmt.Sprintf("%d %s", i, strings.Repeat("x", 16000))})
	}
	if err := a.appendBatch(batch); err != nil {
		t.Fatal(err)
	}
	if len(records(t, dir)) != len(batch) {
		t.Fatal("batch not visible after successful write")
	}
	if err := a.close(); err != nil {
		t.Fatal(err)
	}
	a, err = openArchive(dir, now.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	defer a.close()
	if len(records(t, dir)) != len(batch) {
		t.Fatal("batch lost across reopen")
	}
}
