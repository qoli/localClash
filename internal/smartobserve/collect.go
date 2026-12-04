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
)

// Collect incrementally consumes the independent collector's immutable-named
// archive segments. It never moves or truncates the source logs.
func Collect(dir, archiveDir string, now time.Time) (int, error) {
	added := 0
	err := withStore(dir, true, func(s *store) error {
		paths, err := filepath.Glob(filepath.Join(archiveDir, "mihomo-*.jsonl"))
		if err != nil {
			return err
		}
		if _, err := os.Stat(archiveDir); err != nil {
			return fmt.Errorf("read Mihomo archive: %w", err)
		}
		sort.Strings(paths)
		for _, path := range paths {
			path, err = filepath.Abs(path)
			if err != nil {
				return err
			}
			f, err := os.Open(path)
			if errors.Is(err, os.ErrNotExist) {
				// The source archive can expire a segment during this read.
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
			info, err := f.Stat()
			if err != nil {
				f.Close()
				return err
			}
			if !info.Mode().IsRegular() {
				f.Close()
				return fmt.Errorf("archive input is not regular: %s", path)
			}
			offset, err := s.offset(path)
			if err != nil {
				f.Close()
				return err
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
				source := fmt.Sprintf("%s:%d", path, offset)
				switch record.Kind {
				case "log":
					e, err := Parse(record.Message, record.ReceivedAt, source, "")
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
				offset += int64(len(data))
			}
			f.Close()
			n, err := s.append(events, &cursor{Path: path, Offset: offset})
			added += n
			if err != nil {
				return err
			}
		}
		return s.checkpoint(Poll{At: now, ArchiveDir: archiveDir})
	})
	return added, err
}

func Run(ctx context.Context, dir, archiveDir string, interval time.Duration) error {
	if interval <= 0 {
		return errors.New("observation interval must be positive")
	}
	if _, err := Collect(dir, archiveDir, time.Now()); err != nil {
		return err
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case now := <-ticker.C:
			if _, err := Collect(dir, archiveDir, now); err != nil {
				return err
			}
		}
	}
}
