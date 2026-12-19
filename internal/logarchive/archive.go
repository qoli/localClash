// Package logarchive persists the existing Mihomo controller log stream.
// It never changes runtime configuration, proxy selection, or runtime lifecycle.
package logarchive

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	Window              = 48 * time.Hour
	Budget        int64 = 32 << 20
	segmentLimit  int64 = 256 << 10
	SweepInterval       = 30 * time.Second
)

type Record struct {
	ReceivedAt time.Time `json:"received_at"`
	Kind       string    `json:"kind"`
	Level      string    `json:"level,omitempty"`
	Message    string    `json:"message,omitempty"`
	Reason     string    `json:"reason,omitempty"`
	Count      uint64    `json:"count,omitempty"`
}

type segment struct {
	path   string
	minute time.Time
	size   int64
}
type archive struct {
	dir          string
	segments     []segment
	file         *os.File
	buffer       *bufio.Writer
	budget       int64
	evicted      uint64
	beforeRemove func(string) error
	window       time.Duration
	overhead     int64
	charged      int64
	oldest       time.Time // lower bound, including segments appended after a clock rollback
}

func openArchive(dir string, now time.Time) (*archive, error) {
	return openObservedArchive(dir, now, nil)
}

func openObservedArchive(dir string, now time.Time, beforeRemove func(string) error) (*archive, error) {
	return openPolicyArchive(dir, now, beforeRemove, Budget, Window)
}

func openPolicyArchive(dir string, now time.Time, beforeRemove func(string) error, budget int64, window time.Duration) (*archive, error) {
	return openRetainingPolicyArchive(dir, now, beforeRemove, budget, window, false)
}

func openRetainingPolicyArchive(dir string, now time.Time, beforeRemove func(string) error, budget int64, window time.Duration, preserveExisting bool) (*archive, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, errors.New("log archive directory is required")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, errors.New("log archive must be a real directory")
	}
	if info.Mode().Perm() != 0700 {
		if err := os.Chmod(dir, 0700); err != nil {
			return nil, err
		}
	}
	if budget < segmentLimit || window <= 0 {
		return nil, errors.New("invalid archive storage policy")
	}
	a := &archive{dir: dir, budget: budget, window: window, beforeRemove: beforeRemove}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), "mihomo-") || !strings.HasSuffix(entry.Name(), ".jsonl") {
			info, err := entry.Info()
			if err != nil {
				return nil, err
			}
			a.overhead += charge(info.Size())
			continue
		}
		parts := strings.Split(entry.Name(), "-")
		if len(parts) != 3 {
			return nil, fmt.Errorf("invalid archive segment name: %s", entry.Name())
		}
		minute, err := time.Parse("20060102T1504Z", parts[1])
		if err != nil {
			return nil, err
		}
		info, err := entry.Info()
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
			return nil, fmt.Errorf("archive segment must be regular and 0600: %s", entry.Name())
		}
		if info.Size() > segmentLimit {
			return nil, fmt.Errorf("oversized archive segment: %s", entry.Name())
		}
		a.addSegment(segment{filepath.Join(dir, entry.Name()), minute, info.Size()})
	}
	sort.Slice(a.segments, func(i, j int) bool { return a.segments[i].path < a.segments[j].path })
	if err := a.prune(now); err != nil {
		return nil, err
	}
	// A new Core can repartition the total budget. Do not destroy existing
	// unexpired raw evidence merely because its new reservation is smaller.
	if preserveExisting && a.used() > a.budget {
		return nil, fmt.Errorf("existing raw archive exceeds its reservation: used %d bytes, budget %d bytes; source files preserved", a.used(), a.budget)
	}
	for a.used() > a.budget {
		if err := a.removeFirst(); err != nil {
			return nil, err
		}
		a.evicted++
	}
	return a, nil
}

// Charge at least one 4 KiB block per segment so small minute files do not
// bypass the storage budget. Filesystem metadata is outside this budget.
func charge(n int64) int64 {
	if n == 0 {
		return 4096
	}
	return ((n + 4095) / 4096) * 4096
}

func (a *archive) addSegment(s segment) {
	if len(a.segments) == 0 || s.minute.Before(a.oldest) {
		a.oldest = s.minute
	}
	a.segments = append(a.segments, s)
	a.charged += charge(s.size)
}

func (a *archive) used() int64 { return a.overhead + a.charged }

func (a *archive) close() error {
	if a.file != nil {
		err := errors.Join(a.buffer.Flush(), a.file.Close())
		a.file = nil
		a.buffer = nil
		return err
	}
	return nil
}
func (a *archive) removeFirst() error {
	if len(a.segments) == 0 {
		return errors.New("no archive segment to evict")
	}
	return a.remove(0)
}

func (a *archive) remove(index int) error {
	if index == len(a.segments)-1 {
		if err := a.close(); err != nil {
			return err
		}
	}
	path := a.segments[index].path
	if a.beforeRemove != nil {
		if err := a.beforeRemove(path); err != nil {
			return fmt.Errorf("observe archive before removal %s: %w", filepath.Base(path), err)
		}
	}
	// Consumption may need the database. Finish it before taking the exclusive
	// file lease, so a reader waiting for that database cannot deadlock us.
	unlock, err := lockRetirement(a.dir)
	if err != nil {
		return err
	}
	defer unlock()
	if err := os.Remove(path); err != nil {
		return err
	}
	// Commit accounting only after consumption and unlink both succeeded.
	a.charged -= charge(a.segments[index].size)
	if index == 0 {
		a.segments[0] = segment{}
		a.segments = a.segments[1:]
	} else {
		a.segments = append(a.segments[:index], a.segments[index+1:]...)
	}
	return nil
}

func (a *archive) prune(now time.Time) error {
	// Expire whole minute buckets conservatively, one minute before the exact
	// cutoff. With a 30s sweep this never intentionally retains >48h records;
	// at most two minutes near the lower boundary are discarded early.
	window := a.window
	if window == 0 {
		window = Window
	}
	cutoff := now.UTC().Add(-window + time.Minute)
	if len(a.segments) == 0 || a.oldest.After(cutoff) {
		return nil
	}
	// Arrival order need not be chronological. Recompute the bound only
	// when something can expire, retaining the safe old bound on failure.
	var oldest time.Time
	for i := 0; i < len(a.segments); {
		s := a.segments[i]
		if s.minute.After(cutoff) {
			if i == 0 || s.minute.Before(oldest) {
				oldest = s.minute
			}
			i++
			continue
		}
		if err := a.remove(i); err != nil {
			return err
		}
	}
	a.oldest = oldest
	return nil
}

func (a *archive) append(r Record) error {
	return a.appendBatch([]Record{r})
}

// Flush the records currently received together, rather than issuing one small
// filesystem write for every debug line. Rotation flushes its segment first.
func (a *archive) appendBatch(records []Record) error {
	for _, r := range records {
		if err := a.appendRecord(r); err != nil {
			return err
		}
	}
	if a.buffer != nil {
		return a.buffer.Flush()
	}
	return nil
}

func (a *archive) appendRecord(r Record) error {
	if err := a.prune(r.ReceivedAt); err != nil {
		return err
	}
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if len(data) > 32<<10 {
		return errors.New("archive record exceeds 32 KiB")
	}
	minute := r.ReceivedAt.UTC().Truncate(time.Minute)
	if a.file != nil && (!a.segments[len(a.segments)-1].minute.Equal(minute) || a.segments[len(a.segments)-1].size+int64(len(data)) > segmentLimit) {
		if err := a.close(); err != nil {
			return err
		}
	}
	extra := charge(int64(len(data)))
	if a.file != nil {
		s := a.segments[len(a.segments)-1]
		extra = charge(s.size+int64(len(data))) - charge(s.size)
	}
	for a.used()+extra > a.budget {
		if err := a.removeFirst(); err != nil {
			return err
		}
		a.evicted++
		if a.file == nil {
			extra = charge(int64(len(data)))
		}
	}
	if a.file == nil {
		f, err := os.CreateTemp(a.dir, "mihomo-"+minute.Format("20060102T1504Z")+"-*.jsonl")
		if err != nil {
			return err
		}
		a.file = f
		a.buffer = bufio.NewWriterSize(f, int(segmentLimit))
		a.addSegment(segment{path: f.Name(), minute: minute})
	}
	n, err := a.buffer.Write(data)
	last := &a.segments[len(a.segments)-1]
	a.charged += charge(last.size+int64(n)) - charge(last.size)
	last.size += int64(n)
	if err != nil {
		return err
	}
	return nil
}
