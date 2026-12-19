package smartobserve

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	bolt "go.etcd.io/bbolt"
)

var segmentBucket = []byte("detail_segments")
var managedIDs = []byte("detail_ids")
var summaryBucket = []byte("summary_segments")

type managedStore struct {
	dir    string
	policy StoragePolicy
}

type detailSegment struct {
	File   string    `json:"file"`
	Minute time.Time `json:"minute"`
	Latest time.Time `json:"latest"`
}

type StorageStatus struct {
	SchemaVersion      int                      `json:"schema_version"`
	DeveloperRaw       bool                     `json:"developer_raw"`
	BudgetBytes        int64                    `json:"budget_bytes"`
	StateBudgetBytes   int64                    `json:"state_budget_bytes"`
	DetailBudgetBytes  int64                    `json:"detail_budget_bytes"`
	SummaryBudgetBytes int64                    `json:"summary_budget_bytes"`
	ArchiveBudgetBytes int64                    `json:"archive_budget_bytes"`
	DetailWindow       string                   `json:"detail_window"`
	SummaryWindow      string                   `json:"summary_window"`
	DetailBytes        int64                    `json:"detail_bytes"`
	SummaryBytes       int64                    `json:"summary_bytes"`
	StateBytes         int64                    `json:"state_bytes"`
	RetiredBefore      time.Time                `json:"retired_before"`
	MaintainedAt       time.Time                `json:"maintained_at"`
	CatalogCompaction  *CatalogCompactionStatus `json:"catalog_compaction,omitempty"`
}

func readLayout(dir string) error {
	b, err := os.ReadFile(filepath.Join(dir, "storage-layout.json"))
	if err != nil {
		return err
	}
	var layout struct {
		Version int `json:"version"`
	}
	if err = json.Unmarshal(b, &layout); err != nil {
		return err
	}
	if layout.Version != 2 {
		return errors.New("unsupported observation storage layout")
	}
	return nil
}

func withManagedStore(dir string, write bool, fn func(*store) error) error {
	if err := readLayout(dir); err != nil {
		return err
	}
	p, err := ReadStoragePolicy(dir)
	if err != nil {
		return err
	}
	return withManagedRoot(filepath.Join(dir, "bounded"), p, write, fn)
}

func withManagedRoot(root string, p StoragePolicy, write bool, fn func(*store) error) error {
	return withStoreFile(root, "state.db", write, func(s *store) error {
		var before int64
		if write {
			before = logicalStateBytes(s.tx)
		}
		if write {
			for _, bucket := range [][]byte{segmentBucket, managedIDs, summaryBucket} {
				if _, err := s.tx.CreateBucketIfNotExists(bucket); err != nil {
					return err
				}
			}
		} else if s.tx.Bucket(segmentBucket) == nil || s.tx.Bucket(managedIDs) == nil {
			return errors.New("observation storage lacks segment catalog")
		}
		s.managed = &managedStore{dir: root, policy: p}
		if !write {
			// Root's shared lock pins the catalog. Writers publish immutable data
			// before committing its catalog/cursor; readers never see half a poll.
			var closers []*bolt.DB
			defer func() {
				for _, db := range closers {
					db.Close()
				}
			}()
			defer func() {
				for _, child := range s.children {
					child.tx.Rollback()
				}
			}()
			err := s.tx.Bucket(segmentBucket).ForEach(func(_, value []byte) error {
				var seg detailSegment
				if err := json.Unmarshal(value, &seg); err != nil {
					return err
				}
				path := filepath.Join(root, "details", seg.File)
				db, err := bolt.Open(path, 0600, &bolt.Options{ReadOnly: true})
				if err != nil {
					return err
				}
				closers = append(closers, db)
				tx, err := db.Begin(false)
				if err != nil {
					return err
				}
				name := seg.File
				s.children = append(s.children, &store{tx: tx, live: func(id string) bool {
					return string(s.tx.Bucket(managedIDs).Get([]byte(id))) == name
				}})
				return nil
			})
			if err != nil {
				return err
			}
		}
		if err := fn(s); err != nil {
			return err
		}
		if write {
			info, err := os.Stat(filepath.Join(root, "state.db"))
			if err != nil {
				return err
			}
			delta := logicalStateBytes(s.tx) - before
			if delta < 0 {
				delta = 0
			}
			if storageCharge(info.Size())+delta*3+128<<10 > p.StateBudget() {
				return capacityError("observation state capacity exhausted; ingestion cursor was not committed")
			}
		}
		return nil
	})
}

func logicalStateBytes(tx *bolt.Tx) int64 {
	var n int64
	_ = tx.ForEach(func(_ []byte, b *bolt.Bucket) error {
		return b.ForEach(func(k, v []byte) error { n += int64(len(k) + len(v) + 16); return nil })
	})
	return n
}

func segmentKey(seg detailSegment) []byte { return []byte(indexTime(seg.Minute) + "/" + seg.File) }

func (s *store) appendManaged(events []Event, position *cursor) (int, error) {
	floor, err := time.Parse(time.RFC3339Nano, string(s.tx.Bucket(metaBucket).Get([]byte("retired_before"))))
	if err != nil {
		return 0, fmt.Errorf("read storage retirement watermark: %w", err)
	}
	groups := map[string][]Event{}
	type pendingPosition struct {
		group string
		index int
	}
	seen := map[string]pendingPosition{}
	for _, e := range events {
		if e.ID == "" || e.At.IsZero() || e.SchemaVersion != SchemaVersion {
			return 0, errors.New("invalid observation record")
		}
		// This durable source-time watermark applies to imports and recreated
		// archive names too. Receipt/restart time never makes old evidence fresh.
		if e.At.Before(floor) {
			continue
		}
		if position, ok := seen[e.ID]; ok {
			old := groups[position.group][position.index]
			if e.Traffic != nil && digest([]any{old.SourceIP, old.Destination, old.Network, old.Traffic}) != digest([]any{e.SourceIP, e.Destination, e.Network, e.Traffic}) {
				return 0, fmt.Errorf("conflicting traffic sample part %s", e.ID)
			}
			if old.CoreVersion != "" && e.CoreVersion != "" && old.CoreVersion != e.CoreVersion {
				return 0, fmt.Errorf("conflicting core versions for observation %s", e.ID)
			}
			if old.CoreVersion == "" && e.CoreVersion != "" {
				old.CoreVersion = e.CoreVersion
				old.Missing = removeMissing(old.Missing, "core_version")
				groups[position.group][position.index] = old
			}
			continue
		}
		if name := s.tx.Bucket(managedIDs).Get([]byte(e.ID)); name != nil {
			var old Event
			if err := withStoreFile(filepath.Join(s.managed.dir, "details"), string(name), false, func(part *store) error {
				return decodeStoredEvent(part.tx.Bucket(eventBucket).Get([]byte(e.ID)), &old)
			}); err != nil {
				return 0, err
			}
			if e.Traffic != nil && digest([]any{old.SourceIP, old.Destination, old.Network, old.Traffic}) != digest([]any{e.SourceIP, e.Destination, e.Network, e.Traffic}) {
				return 0, fmt.Errorf("conflicting traffic sample part %s", e.ID)
			}
			if old.CoreVersion != "" && e.CoreVersion != "" && old.CoreVersion != e.CoreVersion {
				return 0, fmt.Errorf("conflicting core versions for observation %s", e.ID)
			}
			if old.CoreVersion != "" || e.CoreVersion == "" {
				continue
			}
			old.CoreVersion = e.CoreVersion
			old.Missing = removeMissing(old.Missing, "core_version")
			e = old
		}
		minute := e.At.UTC().Truncate(time.Minute).Format("20060102T1504Z")
		seen[e.ID] = pendingPosition{group: minute, index: len(groups[minute])}
		groups[minute] = append(groups[minute], e)
	}
	keys := make([]string, 0, len(groups))
	for key := range groups {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	added := 0
	for _, key := range keys {
		minute, _ := time.Parse("20060102T1504Z", key)
		pending := groups[key]
		// Ingestion transactions are bounded by source segment size. Splitting
		// an immutable file does not split a logical TrafficSample batch.
		for len(pending) > 0 {
			n, size := 0, 0
			for n < len(pending) {
				b, err := json.Marshal(pending[n])
				if err != nil {
					return added, err
				}
				if n > 0 && size+len(b) > 256<<10 {
					break
				}
				size += len(b)
				n++
			}
			file, err := s.writeDetail(minute, pending[:n], int64(size))
			if err != nil {
				return added, err
			}
			seg := detailSegment{File: file, Minute: minute}
			for _, e := range pending[:n] {
				if e.At.After(seg.Latest) {
					seg.Latest = e.At
				}
				if e.Traffic != nil {
					for _, w := range e.Traffic.Windows {
						if w.At.After(seg.Latest) {
							seg.Latest = w.At
						}
					}
				}
			}
			data, _ := json.Marshal(seg)
			if err := s.tx.Bucket(segmentBucket).Put(segmentKey(seg), data); err != nil {
				return added, err
			}
			for _, e := range pending[:n] {
				if s.tx.Bucket(managedIDs).Get([]byte(e.ID)) == nil {
					added++
				}
				if err := s.tx.Bucket(managedIDs).Put([]byte(e.ID), []byte(file)); err != nil {
					return added, err
				}
				if e.Traffic != nil {
					key := fmt.Sprintf("%020d/%s/%s", s.tx.ID(), minute.Format("20060102T1504Z"), trafficBatchKey(e))
					if err := s.tx.Bucket(rewardChangeBucket).Put([]byte(key), []byte(trafficBatchKey(e))); err != nil {
						return added, err
					}
				}
			}
			pending = pending[n:]
		}
	}
	if position != nil {
		if err := s.tx.Bucket(cursorBucket).Put([]byte(position.Path), []byte(fmt.Sprint(position.Offset))); err != nil {
			return added, err
		}
	}
	return added, nil
}

func removeMissing(fields []string, field string) []string {
	out := []string{}
	for _, f := range fields {
		if f != field {
			out = append(out, f)
		}
	}
	return out
}

func (s *store) writeDetail(minute time.Time, events []Event, payload int64) (string, error) {
	dir := filepath.Join(s.managed.dir, "details")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	used, err := storageBytes(dir)
	if err != nil {
		return "", err
	}
	// Reserve COW/index/metadata headroom before opening a new immutable DB.
	// Each file contains at most one source-sized chunk, not an entire history.
	if used+payload*3+64<<10 > s.managed.policy.DetailBudget() {
		return "", capacityError("observation detail capacity exhausted; active evidence was preserved")
	}
	f, err := os.CreateTemp(dir, minute.Format("20060102T1504Z")+"-*.db")
	if err != nil {
		return "", err
	}
	path := f.Name()
	f.Close()
	// withStoreFile initializes a new store when the file does not exist.
	if err := os.Remove(path); err != nil {
		return "", err
	}
	name := filepath.Base(path)
	err = withStoreFile(dir, name, true, func(part *store) error { part.compressed = true; _, err := part.append(events, nil); return err })
	if err == nil {
		var nowUsed int64
		nowUsed, err = storageBytes(dir)
		if err == nil && nowUsed > s.managed.policy.DetailBudget() {
			err = capacityError("observation detail capacity exhausted")
		}
	}
	if err != nil {
		os.Remove(path)
		return "", err
	}
	return name, syncStorageDir(dir)
}

func syncStorageDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

// MaintainStorage runs between ingestion transactions. It folds closed minute
// groups once, commits their retirement watermark, then unlinks their files.
// A crash can leave an orphan, but cannot publish missing or duplicate data.
func MaintainStorage(dir string, now time.Time) (StorageStatus, error) {
	var status StorageStatus
	unlock, err := lockStore(dir, true)
	if err != nil {
		return status, err
	}
	defer unlock()
	if err := readLayout(dir); err != nil {
		return status, err
	}
	p, err := ReadStoragePolicy(dir)
	if err != nil {
		return status, err
	}
	root := filepath.Join(dir, "bounded")
	err = maintainRoot(dir, root, p, now, &status)
	if status.CatalogCompaction != nil {
		// Keep the most recent attempt even when maintenance failed, or a later
		// poll has no need to compact. A retry must not erase its original cause.
		status.CatalogCompaction.At = now
		err = errors.Join(err, writeStorageJSON(filepath.Join(dir, "catalog-compaction-status.json"), status.CatalogCompaction))
	}
	if err == nil {
		err = writeStorageJSON(filepath.Join(dir, "storage-status.json"), status)
	}
	return status, err
}

// Caller holds dir's exclusive store lease across every catalog transaction,
// file removal and compaction; root can also be an unpublished migration stage.
func maintainRoot(dir, root string, p StoragePolicy, now time.Time, status *StorageStatus) error {
	// Retire expired summary catalog entries in their own committed
	// transaction. A later rollup can fail without undoing this reclamation.
	// Readers hold the same store lease, so no reader can observe a catalog
	// entry whose file is being removed.
	if err := expireSummaries(root, p, now); err != nil {
		return err
	}
	var retired []detailSegment
	err := withManagedRoot(root, p, true, func(s *store) error {
		groups := map[string][]detailSegment{}
		live := map[string]bool{}
		protected := map[string]bool{}
		floor := now.UTC().Add(-DetailWindow).Truncate(time.Minute)
		if err := s.tx.Bucket(segmentBucket).ForEach(func(_, data []byte) error {
			var seg detailSegment
			if err := json.Unmarshal(data, &seg); err != nil {
				return err
			}
			live[seg.File] = true
			key := seg.Minute.Format("20060102T1504Z")
			if !seg.Latest.Before(now.Add(-DetailWindow)) {
				protected[key] = true
			}
			if !seg.Minute.Add(time.Minute).After(now.Add(-DetailWindow)) {
				key := seg.Minute.Format("20060102T1504Z")
				groups[key] = append(groups[key], seg)
			}
			return nil
		}); err != nil {
			return err
		}
		for key := range protected {
			delete(groups, key)
			at, _ := time.Parse("20060102T1504Z", key)
			if at.Before(floor) {
				floor = at
			}
		}
		// Unpublished chunks left by a failed transaction have no live IDs.
		files, err := filepath.Glob(filepath.Join(root, "details", "*.db"))
		if err != nil {
			return err
		}
		for _, path := range files {
			if !live[filepath.Base(path)] {
				if err := os.Remove(path); err != nil {
					return err
				}
			}
		}
		keys := make([]string, 0, len(groups))
		for key := range groups {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			segments := groups[key]
			if !p.expireOnly {
				if err := foldSegments(dir, root, s, segments, now); err != nil {
					return err
				}
			}
			for _, seg := range segments {
				if err := withStoreFile(filepath.Join(root, "details"), seg.File, false, func(part *store) error {
					return part.tx.Bucket(eventBucket).ForEach(func(id, _ []byte) error {
						if string(s.tx.Bucket(managedIDs).Get(id)) == seg.File {
							return s.tx.Bucket(managedIDs).Delete(id)
						}
						return nil
					})
				}); err != nil {
					return err
				}
				if err := s.tx.Bucket(segmentBucket).Delete(segmentKey(seg)); err != nil {
					return err
				}
				retired = append(retired, seg)
			}
		}
		if old := s.tx.Bucket(metaBucket).Get([]byte("retired_before")); old != nil {
			at, err := time.Parse(time.RFC3339Nano, string(old))
			if err != nil {
				return err
			}
			if at.After(floor) {
				floor = at
			}
		}
		if err := s.tx.Bucket(metaBucket).Put([]byte("retired_before"), []byte(floor.Format(time.RFC3339Nano))); err != nil {
			return err
		}
		// Journal entries and path cursors are working state too.
		var remove [][]byte
		if err := s.tx.Bucket(rewardChangeBucket).ForEach(func(k, _ []byte) error {
			parts := strings.SplitN(string(k), "/", 3)
			if len(parts) != 3 {
				return errors.New("invalid managed reward journal")
			}
			at, err := time.Parse("20060102T1504Z", parts[1])
			if err != nil {
				return err
			}
			if at.Before(floor) {
				remove = append(remove, bytes.Clone(k))
			}
			return nil
		}); err != nil {
			return err
		}
		for _, k := range remove {
			if err := s.tx.Bucket(rewardChangeBucket).Delete(k); err != nil {
				return err
			}
		}
		remove = nil
		if err := s.tx.Bucket(cursorBucket).ForEach(func(k, _ []byte) error {
			parts := strings.Split(filepath.Base(string(k)), "-")
			if len(parts) == 3 && parts[0] == "mihomo" {
				if at, err := time.Parse("20060102T1504Z", parts[1]); err == nil && at.Add(time.Minute).Before(floor) {
					remove = append(remove, bytes.Clone(k))
					return nil
				}
			}
			if _, err := os.Stat(string(k)); errors.Is(err, os.ErrNotExist) {
				remove = append(remove, bytes.Clone(k))
			} else if err != nil {
				return err
			}
			return nil
		}); err != nil {
			return err
		}
		for _, k := range remove {
			if err := s.tx.Bucket(cursorBucket).Delete(k); err != nil {
				return err
			}
		}
		status.RetiredBefore = floor
		return nil
	})
	if err != nil {
		return err
	}
	for _, seg := range retired {
		if err := os.Remove(filepath.Join(root, "details", seg.File)); err != nil {
			return err
		}
	}
	if err := removeEmptySummaryDirs(root); err != nil {
		return err
	}
	status.CatalogCompaction, err = compactState(root, p)
	if err != nil {
		return err
	}
	status.SchemaVersion, status.DeveloperRaw, status.BudgetBytes = 1, p.DeveloperRaw, p.Budget()
	status.StateBudgetBytes, status.DetailBudgetBytes, status.SummaryBudgetBytes, status.ArchiveBudgetBytes = p.StateBudget(), p.DetailBudget(), p.SummaryBudget(), p.ArchiveBudget()
	status.DetailWindow, status.SummaryWindow, status.MaintainedAt = DetailWindow.String(), SummaryWindow.String(), now
	status.DetailBytes, err = storageBytes(filepath.Join(root, "details"))
	if err != nil {
		return err
	}
	status.SummaryBytes, err = storageBytes(filepath.Join(root, "summaries"))
	if err != nil {
		return err
	}
	info, err := os.Stat(filepath.Join(root, "state.db"))
	if err != nil {
		return err
	}
	status.StateBytes = storageCharge(info.Size())
	if status.StateBytes > p.StateBudget() {
		return capacityError("observation state capacity exhausted")
	}
	return nil
}

// Expiration commits before unlinking. If unlinking fails or the process stops,
// the next maintenance pass removes the unreferenced file; no published row is
// lost. Unexpired files stay referenced and never become quota victims. Caller
// must keep the outer exclusive store lease through catalog commit and unlink.
func expireSummaries(root string, p StoragePolicy, now time.Time) error {
	live := map[string]bool{}
	if err := withManagedRoot(root, p, true, func(s *store) error {
		var expired [][]byte
		if err := s.tx.Bucket(summaryBucket).ForEach(func(k, data []byte) error {
			var seg summarySegment
			if err := json.Unmarshal(data, &seg); err != nil {
				return err
			}
			if !seg.End.After(now.Add(-SummaryWindow)) {
				expired = append(expired, bytes.Clone(k))
			} else {
				live[seg.File] = true
			}
			return nil
		}); err != nil {
			return err
		}
		for _, key := range expired {
			if err := s.tx.Bucket(summaryBucket).Delete(key); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}
	files, err := filepath.Glob(filepath.Join(root, "summaries", "*", "*.json.gz"))
	if err != nil {
		return err
	}
	for _, path := range files {
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if !live[rel] {
			if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	return removeEmptySummaryDirs(root)
}

func removeEmptySummaryDirs(root string) error {
	dirs, err := filepath.Glob(filepath.Join(root, "summaries", "*"))
	if err != nil {
		return err
	}
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		if len(entries) == 0 {
			if err := os.Remove(dir); err != nil {
				return err
			}
		}
	}
	return nil
}

type CatalogCompactionStatus struct {
	At                   time.Time `json:"at"`
	State                string    `json:"state"`
	Strategy             string    `json:"strategy"`
	Attempts             int       `json:"attempts"`
	InitialError         string    `json:"initial_error,omitempty"`
	RetryError           string    `json:"retry_error,omitempty"`
	StateBudgetBytes     int64     `json:"state_budget_bytes"`
	WorkspaceBudgetBytes int64     `json:"workspace_budget_bytes"`
	RequiredBytes        int64     `json:"required_bytes,omitempty"`
	OriginalBytes        int64     `json:"original_bytes"`
	CompactedBytes       int64     `json:"compacted_bytes,omitempty"`
}

type catalogWorkspaceError struct {
	required int64
	budget   int64
}

func (e *catalogWorkspaceError) Error() string {
	return fmt.Sprintf("insufficient observation state capacity for catalog compaction: need %d bytes, workspace budget %d bytes", e.required, e.budget)
}

// Only the small catalog is compacted, with the caller's exclusive storage
// lease. The normal attempt stays within the state reservation. A capacity
// refusal can borrow unused detail/summary reservations for its temporary copy;
// archive writers retain their entire reservation and the final catalog must
// still fit StateBudget. No stored evidence is evicted to make the retry fit.
func compactState(root string, p StoragePolicy) (*CatalogCompactionStatus, error) {
	path := filepath.Join(root, "state.db")
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if info.Size() < p.StateBudget()/2 {
		return nil, nil
	}
	status := &CatalogCompactionStatus{State: "failed", Strategy: "state_reservation", Attempts: 1,
		StateBudgetBytes: p.StateBudget(), WorkspaceBudgetBytes: p.StateBudget(), OriginalBytes: storageCharge(info.Size())}
	n, err := compactStateAttempt(root, p.StateBudget(), p.StateBudget())
	if err == nil {
		status.State, status.CompactedBytes = "compacted", n
		return status, nil
	}
	status.InitialError = err.Error()
	var capacity *catalogWorkspaceError
	if !errors.As(err, &capacity) {
		return status, err
	}
	status.RequiredBytes = capacity.required
	detail, lookupErr := storageBytes(filepath.Join(root, "details"))
	if lookupErr != nil {
		status.RetryError = lookupErr.Error()
		return status, errors.Join(err, lookupErr)
	}
	summary, lookupErr := storageBytes(filepath.Join(root, "summaries"))
	if lookupErr != nil {
		status.RetryError = lookupErr.Error()
		return status, errors.Join(err, lookupErr)
	}
	// Other catalog writers are excluded by lockStore. The archive can keep
	// growing to its full independent reservation during the retry.
	workspace := p.StateBudget() + p.DetailBudget() + p.SummaryBudget() - detail - summary
	status.WorkspaceBudgetBytes = workspace
	if workspace <= p.StateBudget() || workspace < capacity.required {
		status.RetryError = fmt.Sprintf("catalog compaction retry lacks unused tier capacity: need %d bytes, available %d bytes", capacity.required, workspace)
		return status, errors.Join(err, capacityError(status.RetryError))
	}
	status.Strategy, status.Attempts = "unused_detail_summary_capacity", 2
	n, retryErr := compactStateAttempt(root, p.StateBudget(), workspace)
	if retryErr != nil {
		status.RetryError = retryErr.Error()
		return status, errors.Join(err, fmt.Errorf("catalog compaction retry: %w", retryErr))
	}
	status.State, status.CompactedBytes = "recovered", n
	return status, nil
}

func compactStateAttempt(root string, finalBudget, workspaceBudget int64) (int64, error) {
	path := filepath.Join(root, "state.db")
	info, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	source, err := bolt.Open(path, 0600, &bolt.Options{ReadOnly: true})
	if err != nil {
		return 0, err
	}
	defer source.Close()
	var logical int64
	if err := source.View(func(tx *bolt.Tx) error { logical = logicalStateBytes(tx); return nil }); err != nil {
		return 0, err
	}
	// Compact fills leaf pages. A single bounded catalog transaction avoids
	// intermediate COW generations; allow branch pages and the final epoch.
	required := storageCharge(info.Size()) + logical + logical/2 + 128<<10
	if required > workspaceBudget {
		return 0, &catalogWorkspaceError{required: required, budget: workspaceBudget}
	}
	pending := filepath.Join(root, ".state-compact.db")
	if err := os.Remove(pending); err != nil && !errors.Is(err, os.ErrNotExist) {
		return 0, err
	}
	defer os.Remove(pending)
	dest, err := bolt.Open(pending, 0600, nil)
	if err != nil {
		return 0, err
	}
	dest.AllocSize = 4096
	if err := bolt.Compact(dest, source, 0); err != nil {
		dest.Close()
		return 0, err
	}
	err = dest.Update(func(tx *bolt.Tx) error {
		if err := tx.DeleteBucket(rewardChangeBucket); err != nil {
			return err
		}
		if _, err := tx.CreateBucket(rewardChangeBucket); err != nil {
			return err
		}
		return tx.Bucket(metaBucket).Put([]byte("storage_generation"), []byte(time.Now().UTC().Format(time.RFC3339Nano)))
	})
	err = errors.Join(err, dest.Close())
	if err != nil {
		return 0, err
	}
	newInfo, err := os.Stat(pending)
	if err != nil {
		return 0, err
	}
	compacted := storageCharge(newInfo.Size())
	if compacted > finalBudget {
		return 0, capacityError("compacted observation catalog exceeds state capacity")
	}
	if needed := storageCharge(info.Size()) + compacted + 64<<10; needed > workspaceBudget {
		return 0, &catalogWorkspaceError{required: needed, budget: workspaceBudget}
	}
	if err := os.Rename(pending, path); err != nil {
		return 0, err
	}
	return compacted, syncStorageDir(root)
}
