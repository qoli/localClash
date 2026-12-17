package smartobserve

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"time"

	"localclash/internal/logarchive"
)

// Collect incrementally consumes the independent collector's immutable-named
// archive segments. It never moves or truncates the source logs.
func Collect(dir, archiveDir string, now time.Time) (int, error) {
	return collectSegments(dir, archiveDir, nil, now)
}

// CollectSegment is the collector's before-removal callback. The archive owns
// this closed file and keeps it in place until consumption commits. Consuming
// one segment does not advance last_poll, which describes a complete poll.
func CollectSegment(dir, path string, now time.Time) (int, error) {
	// Most retiring segments were already consumed by the periodic poll. A
	// read-only cursor check can coexist with queries, avoiding a needless
	// write transaction (and allowing retention while a long query runs).
	if hasObservationStore(dir) {
		complete := false
		err := withStore(dir, false, func(s *store) error {
			absolute, err := filepath.Abs(path)
			if err != nil {
				return err
			}
			info, err := os.Stat(absolute)
			if err != nil {
				return err
			}
			if !info.Mode().IsRegular() {
				return fmt.Errorf("archive input is not regular: %s", absolute)
			}
			offset, err := s.offsetForSize(absolute, info.Size())
			complete = err == nil && offset == info.Size()
			return err
		})
		if err != nil || complete {
			return 0, err
		}
	}
	return collectSegments(dir, filepath.Dir(path), []string{path}, now)
}

// A capacity refusal must keep the archive segment in place. Recovery runs
// outside the failed transaction/segment lease and never advances its cursor
// before the same source has committed successfully.
func CollectSegmentWithRetry(ctx context.Context, dir, path string, interval time.Duration) error {
	return RetryStorageOperation(ctx, dir, "retirement", interval, func(now time.Time, retry bool) error {
		if retry {
			if err := maintainObservationStorage(dir, now); err != nil {
				return err
			}
		}
		_, err := CollectSegment(dir, path, now)
		return err
	})
}

func maintainObservationStorage(dir string, now time.Time) error {
	if _, err := os.Stat(filepath.Join(dir, "storage-layout.json")); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	_, err := MaintainStorage(dir, now)
	return err
}

func hasObservationStore(dir string) bool {
	for _, name := range []string{"observations.db", "storage-layout.json"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
			return true
		}
	}
	return false
}

// The archive lease prevents retention while the cursor is checked. A new
// append after Stat is picked up next poll (or before retirement). Still
// inspect every path, including old minutes, for truncation or a late tail.
func openUnread(s *store, path string) (*os.File, int64, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, 0, err
	}
	if !info.Mode().IsRegular() {
		return nil, 0, fmt.Errorf("archive input is not regular: %s", path)
	}
	offset, err := s.offsetForSize(path, info.Size())
	if err != nil || offset == info.Size() {
		return nil, offset, err
	}
	f, err := os.Open(path)
	return f, offset, err
}

func collectSegments(dir, archiveDir string, paths []string, now time.Time) (int, error) {
	added := 0
	poll := paths == nil
	var release func()
	defer func() {
		if release != nil {
			release()
		}
	}()
	err := withStore(dir, true, func(s *store) error {
		// Database first, segment lease second. In particular, waiting behind a
		// long read-only query does not pin the archive and prevent retention.
		var err error
		release, err = logarchive.RetainSegments(archiveDir)
		if err != nil {
			return fmt.Errorf("retain Mihomo archive: %w", err)
		}
		if poll {
			var err error
			paths, err = filepath.Glob(filepath.Join(archiveDir, "mihomo-*.jsonl"))
			if err != nil {
				return err
			}
			if _, err := os.Stat(archiveDir); err != nil {
				return fmt.Errorf("read Mihomo archive: %w", err)
			}
		}
		sort.Strings(paths)
		for _, path := range paths {
			path, err := filepath.Abs(path)
			if err != nil {
				return err
			}
			f, offset, err := openUnread(s, path)
			if errors.Is(err, os.ErrNotExist) {
				if !poll {
					return fmt.Errorf("read archive before removal: %w", err)
				}
				// A cooperating collector cannot expire files under the lease.
				// External removal still leaves an explicit coverage gap.
				e, _ := finish(Event{SchemaVersion: SchemaVersion, Event: "gap", At: now,
					Reason: "archive_segment_expired_before_read:" + filepath.Base(path)}, now, path)
				n, err := s.append([]Event{e}, nil)
				added += n
				if err != nil {
					return err
				}
				continue
			}
			if err != nil {
				return err
			}
			if f == nil {
				continue
			}
			info, err := f.Stat()
			if err != nil {
				f.Close()
				return err
			}
			if !info.Mode().IsRegular() {
				f.Close()
				return fmt.Errorf("archive input is not regular: %s", path)
			}
			events := []Event{}
			if info.Size() < offset {
				e, _ := finish(Event{SchemaVersion: SchemaVersion, Event: "gap", At: now,
					Reason: "archive_segment_truncated:" + filepath.Base(path)}, now, path)
				events = append(events, e)
				offset = 0
			}
			if _, err := f.Seek(offset, io.SeekStart); err != nil {
				f.Close()
				return err
			}
			r := bufio.NewReader(f)
			for {
				data, err := r.ReadBytes('\n')
				if errors.Is(err, io.EOF) {
					break
				} // an in-progress final line is retried next poll
				if err != nil {
					f.Close()
					return err
				}
				var record struct {
					ReceivedAt time.Time `json:"received_at"`
					Kind       string    `json:"kind"`
					Message    string    `json:"message"`
					Reason     string    `json:"reason"`
					Count      uint64    `json:"count"`
				}
				if err := json.Unmarshal(data, &record); err != nil {
					f.Close()
					return fmt.Errorf("archive %s offset %d: %w", path, offset, err)
				}
				if record.ReceivedAt.IsZero() {
					f.Close()
					return fmt.Errorf("archive %s offset %d lacks receipt time", path, offset)
				}
				// Most developer log lines are not scoring evidence. Validate
				// each envelope, but only allocate a source for consumed events.
				pos := offset
				offset += int64(len(data))
				if record.Kind == "log" && !IsObservation(record.Message) {
					continue
				}
				source := fmt.Sprintf("%s:%d", path, pos)
				switch record.Kind {
				case "log":
					e, err := parseObservation(record.Message, record.ReceivedAt, source, "")
					if err != nil {
						f.Close()
						return fmt.Errorf("%s: %w", source, err)
					}
					if e != nil {
						events = append(events, *e)
					}
				case "gap", "state":
					kind := record.Kind
					if kind == "state" {
						kind = "stream_state"
					}
					e, _ := finish(Event{SchemaVersion: SchemaVersion, Event: kind, At: record.ReceivedAt,
						TimeBasis: "received", Reason: fmt.Sprintf("%s; count=%d", record.Reason, record.Count)}, record.ReceivedAt, source)
					e.ID = digest([]string{source, kind, e.OriginalAt})
					events = append(events, e)
				default:
					f.Close()
					return fmt.Errorf("unsupported archive record kind %q at %s", record.Kind, source)
				}
			}
			f.Close()
			if !poll && offset != info.Size() {
				return fmt.Errorf("archive segment has an incomplete tail before removal: %s", path)
			}
			n, err := s.append(events, &cursor{Path: path, Offset: offset})
			added += n
			if err != nil {
				return err
			}
		}
		if poll {
			return s.checkpoint(Poll{At: now, ArchiveDir: archiveDir})
		}
		return nil
	})
	return added, err
}

func Run(ctx context.Context, dir, archiveDir string, interval time.Duration) error {
	return RunWithPollHook(ctx, dir, archiveDir, interval, nil)
}

// The hook runs after the database transaction closes. It must not block.
func RunWithPollHook(ctx context.Context, dir, archiveDir string, interval time.Duration, afterPoll func()) error {
	if interval <= 0 {
		return errors.New("observation interval must be positive")
	}
	poll := func() error {
		err := RetryStorageOperation(ctx, dir, "ingestion", interval, func(now time.Time, _ bool) error {
			if err := maintainObservationStorage(dir, now); err != nil {
				return err
			}
			_, err := Collect(dir, archiveDir, now)
			return err
		})
		if err != nil {
			return err
		}
		if afterPoll != nil {
			afterPoll()
		}
		return nil
	}
	if err := poll(); err != nil {
		if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
			return nil
		}
		return err
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if err := poll(); err != nil {
				if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
					return nil
				}
				return err
			}
		}
	}
}
