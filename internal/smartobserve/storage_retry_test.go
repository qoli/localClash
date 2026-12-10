package smartobserve

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func readRetryStatus(t *testing.T, dir, operation string) StorageRetryStatus {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "storage-retry-"+operation+".json"))
	if err != nil {
		t.Fatal(err)
	}
	var status StorageRetryStatus
	if err := json.Unmarshal(raw, &status); err != nil {
		t.Fatal(err)
	}
	return status
}

func TestStorageRetryOnlyAcceptsCapacityCauses(t *testing.T) {
	full := capacityError("detail full")
	ioErr := errors.New("disk write failed")
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"detail", full, true},
		{"catalog", &catalogWorkspaceError{required: 20, budget: 10}, true},
		{"wrapped", fmt.Errorf("collect: %w", full), true},
		{"capacity joined", errors.Join(full, fmt.Errorf("retry: %w", full)), true},
		{"retry I/O after capacity", errors.Join(full, fmt.Errorf("retry: %w", ioErr)), false},
		{"same text not a capacity refusal", errors.New("observation detail capacity exhausted"), false},
		{"cancelled", context.Canceled, false},
		{"nil", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := isStorageCapacityError(tc.err); got != tc.want {
				t.Fatalf("capacity=%t, want %t: %v", got, tc.want, tc.err)
			}
		})
	}
}

func TestStorageRetrySurvivesMoreThanSupervisorRespawnLimit(t *testing.T) {
	dir := t.TempDir()
	attempts := 0
	err := RetryStorageOperation(context.Background(), dir, "ingestion", time.Millisecond, func(_ time.Time, retry bool) error {
		attempts++
		if retry != (attempts > 1) {
			t.Fatal("caller did not know it must maintain before retrying")
		}
		if attempts < 9 {
			return capacityError(fmt.Sprintf("detail refusal %d", attempts))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	status := readRetryStatus(t, dir, "ingestion")
	if status.State != "recovered" || status.Attempts != 9 || status.InitialError != "detail refusal 1" || status.LastError != "detail refusal 8" || status.RecoveredAt.IsZero() || !status.NextRetryAt.IsZero() {
		t.Fatalf("retry lost original cause or stopped at supervisor limit: %+v", status)
	}
	before, _ := os.ReadFile(filepath.Join(dir, "storage-retry-ingestion.json"))
	if err := RetryStorageOperation(context.Background(), dir, "ingestion", time.Millisecond, func(time.Time, bool) error { return nil }); err != nil {
		t.Fatal(err)
	}
	after, _ := os.ReadFile(filepath.Join(dir, "storage-retry-ingestion.json"))
	if !reflect.DeepEqual(before, after) {
		t.Fatal("an ordinary poll erased the recovered failure evidence")
	}
}

func TestStorageRetryCancellationKeepsCapacityEvidence(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	attempts := 0
	err := RetryStorageOperation(ctx, dir, "retirement", time.Hour, func(time.Time, bool) error {
		attempts++
		if attempts == 2 {
			cancel()
		}
		return capacityError("active detail still protected")
	})
	if !errors.Is(err, context.Canceled) || attempts != 2 {
		t.Fatalf("capacity wait could not be cancelled: attempts=%d err=%v", attempts, err)
	}
	status := readRetryStatus(t, dir, "retirement")
	if status.State != "cancelled" || status.InitialError != "active detail still protected" || status.LastError != status.InitialError || !status.NextRetryAt.IsZero() || !status.RecoveredAt.IsZero() {
		t.Fatal(status)
	}
}

func TestStorageRetryStopsOnPermanentFailureAndDiagnosticFailure(t *testing.T) {
	t.Run("I/O after capacity", func(t *testing.T) {
		dir := t.TempDir()
		failure := errors.New("cannot read archive")
		attempts := 0
		err := RetryStorageOperation(context.Background(), dir, "ingestion", time.Millisecond, func(time.Time, bool) error {
			attempts++
			if attempts == 1 {
				return capacityError("detail full")
			}
			return failure
		})
		if !errors.Is(err, failure) || attempts != 2 || !strings.Contains(err.Error(), "detail full") || isStorageCapacityError(err) {
			t.Fatalf("permanent failure hidden as capacity: %v", err)
		}
		status := readRetryStatus(t, dir, "ingestion")
		if status.State != "failed" || status.LastError != failure.Error() || status.InitialError != "detail full" {
			t.Fatal(status)
		}
	})
	t.Run("diagnostic cannot commit", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.Mkdir(filepath.Join(dir, "storage-retry-ingestion.json"), 0700); err != nil {
			t.Fatal(err)
		}
		attempts := 0
		err := RetryStorageOperation(context.Background(), dir, "ingestion", time.Millisecond, func(time.Time, bool) error { attempts++; return capacityError("detail full") })
		if err == nil || attempts != 1 || !strings.Contains(err.Error(), "persist ingestion") || isStorageCapacityError(err) {
			t.Fatalf("unobservable recovery continued: attempts=%d err=%v", attempts, err)
		}
	})
}

func TestDetailCapacityRecoveryReclaimsOrphanAndRetriesOriginalCursor(t *testing.T) {
	for _, raw := range []bool{false, true} {
		t.Run(fmt.Sprintf("developer_raw_%t", raw), func(t *testing.T) {
			dir, archive := t.TempDir(), t.TempDir()
			now := time.Now().UTC()
			if err := PrepareStorage(dir, now); err != nil {
				t.Fatal(err)
			}
			p, _ := ReadStoragePolicy(dir)
			p.NormalBudget, p.DeveloperRaw = 4<<20, raw
			if err := WriteStoragePolicy(dir, p); err != nil {
				t.Fatal(err)
			}
			active := storedTraffic(t, now.Add(-time.Minute), 1, 0, 1, "active", 1, 2_000_000)
			putStoredEvents(t, dir, active)
			liveFiles, _ := filepath.Glob(filepath.Join(dir, "bounded", "details", "*.db"))
			before, _ := os.ReadFile(liveFiles[0])
			orphan := filepath.Join(dir, "bounded", "details", "orphan.db")
			if err := os.WriteFile(orphan, []byte("uncommitted chunk"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Truncate(orphan, p.DetailBudget()); err != nil {
				t.Fatal(err)
			}
			pending := storedTraffic(t, now, 2, 0, 1, "new", 2, 3_000_000)
			payload, _ := json.Marshal(pending)
			path := writeArchive(t, archive, "mihomo-"+now.Format("20060102T1504Z")+"-retry.jsonl", map[string]any{"kind": "log", "received_at": now, "message": TrafficPrefix + string(payload)})
			source, _ := os.ReadFile(path)
			if _, err := CollectSegment(dir, path, now); !isStorageCapacityError(err) || !strings.Contains(err.Error(), "detail capacity") {
				t.Fatalf("did not reproduce real detail capacity refusal: %v", err)
			}
			if err := withStore(dir, false, func(s *store) error {
				offset, err := s.offset(path)
				if offset != 0 {
					t.Fatal("failed transaction advanced the source cursor", offset)
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if err := CollectSegmentWithRetry(context.Background(), dir, path, time.Millisecond); err != nil {
				t.Fatal(err)
			}
			status := readRetryStatus(t, dir, "retirement")
			if status.State != "recovered" || status.Attempts != 2 || !strings.Contains(status.InitialError, "detail capacity") {
				t.Fatal(status)
			}
			if _, err := os.Stat(orphan); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("orphan was not reclaimed", err)
			}
			after, _ := os.ReadFile(liveFiles[0])
			if !reflect.DeepEqual(before, after) {
				t.Fatal("capacity recovery rewrote active detail")
			}
			if err := CollectSegmentWithRetry(context.Background(), dir, path, time.Millisecond); err != nil {
				t.Fatal(err)
			}
			if err := withStore(dir, false, func(s *store) error {
				offset, err := s.offset(path)
				if offset != int64(len(source)) {
					t.Fatal("retry did not commit the full original source", offset)
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
			q, err := Query(dir, Filter{IncludeEvents: true}, now.Add(time.Second))
			if err != nil || len(q.Events) != 2 {
				t.Fatalf("retry lost or duplicated events: %v, count=%d", err, len(q.Events))
			}
			sourceAfter, _ := os.ReadFile(path)
			policyAfter, _ := ReadStoragePolicy(dir)
			if !reflect.DeepEqual(source, sourceAfter) || p != policyAfter {
				t.Fatal("recovery changed source or storage policy")
			}
		})
	}
}

func TestPollingKeepsProtectedDetailAndResumesAfterCapacityReturns(t *testing.T) {
	dir, archive := t.TempDir(), t.TempDir()
	now := time.Now().UTC()
	if err := PrepareStorage(dir, now); err != nil {
		t.Fatal(err)
	}
	p, _ := ReadStoragePolicy(dir)
	p.NormalBudget = 4 << 20
	if err := WriteStoragePolicy(dir, p); err != nil {
		t.Fatal(err)
	}
	putStoredEvents(t, dir, storedTraffic(t, now.Add(-time.Minute), 1, 0, 1, "active", 1, 1000))
	files, _ := filepath.Glob(filepath.Join(dir, "bounded", "details", "*.db"))
	// Preallocation models genuine protected detail pressure. The recovery
	// path must not compact, truncate or evict this active immutable database.
	if err := os.Truncate(files[0], p.DetailBudget()); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(files[0])
	event := storedTraffic(t, now, 2, 0, 1, "pending", 2, 2000)
	body, _ := json.Marshal(event)
	path := writeArchive(t, archive, "mihomo-"+now.Format("20060102T1504Z")+"-poll.jsonl", map[string]any{"kind": "log", "received_at": now, "message": TrafficPrefix + string(body)})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done, polled := make(chan error, 1), make(chan struct{}, 1)
	go func() {
		done <- RunWithPollHook(ctx, dir, archive, 5*time.Millisecond, func() {
			select {
			case polled <- struct{}{}:
			default:
			}
		})
	}()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	check := time.NewTicker(5 * time.Millisecond)
	defer check.Stop()
	waiting := false
	for !waiting {
		select {
		case err := <-done:
			t.Fatal("poller exited instead of waiting for capacity", err)
		case <-polled:
			t.Fatal("failed ingestion reported a successful poll")
		case <-deadline.C:
			t.Fatal("poller never reached capacity retry")
		case <-check.C:
			raw, err := os.ReadFile(filepath.Join(dir, "storage-retry-ingestion.json"))
			var status StorageRetryStatus
			if err == nil && json.Unmarshal(raw, &status) == nil {
				waiting = status.State == "waiting_capacity" && status.Attempts >= 8
			}
		}
	}
	after, _ := os.ReadFile(files[0])
	if !reflect.DeepEqual(before, after) {
		t.Fatal("retry changed protected detail to make room")
	}
	if err := withStore(dir, false, func(s *store) error {
		offset, err := s.offset(path)
		if offset != 0 {
			t.Fatal("capacity wait committed a failed source cursor", offset)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	// Restore capacity as an external fixture action, not a production policy
	// change made by the collector. The same process must retry the same source.
	p.NormalBudget = DefaultStorageBudget
	if err := WriteStoragePolicy(dir, p); err != nil {
		t.Fatal(err)
	}
	select {
	case <-polled:
	case err := <-done:
		t.Fatal("poller failed on recovery", err)
	case <-time.After(5 * time.Second):
		t.Fatal("poller did not resume")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	status := readRetryStatus(t, dir, "ingestion")
	q, err := Query(dir, Filter{IncludeEvents: true}, now.Add(time.Second))
	if err != nil || len(q.Events) != 2 || status.State != "recovered" || status.Attempts < 9 {
		t.Fatalf("capacity recovery lost source or active evidence: state=%+v count=%d err=%v", status, len(q.Events), err)
	}
}
