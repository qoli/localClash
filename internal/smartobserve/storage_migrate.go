package smartobserve

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// PrepareStorage is the only layout transition. The old DB is read-only and
// remains authoritative until the complete bounded store is synced/published.
// Staging is streamed a minute at a time; no second copy of the old DB is made.
func PrepareStorage(dir string, now time.Time) error {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	unlock, err := lockStore(dir, true)
	if err != nil {
		return err
	}
	defer unlock()
	if err := readLayout(dir); err == nil {
		// Publication may have committed just before a crash. Removing this
		// obsolete source does not require reopening or replaying it.
		if err := os.Remove(filepath.Join(dir, "observations.db")); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	p, err := ReadStoragePolicy(dir)
	if err != nil {
		return err
	}
	stage := filepath.Join(dir, ".storage-migration")
	root := filepath.Join(dir, "bounded")
	for _, path := range []string{stage, root} {
		if _, err := os.Stat(path); err == nil {
			data, err := os.ReadFile(filepath.Join(path, "migration-owner.json"))
			if err != nil {
				return fmt.Errorf("unrecognized storage migration directory %s: %w", path, err)
			}
			var marker struct {
				Version int    `json:"version"`
				Owner   string `json:"owner"`
			}
			if err := json.Unmarshal(data, &marker); err != nil || marker.Version != 2 || marker.Owner != "localclash-log-storage" {
				return errors.New("invalid observation migration ownership")
			}
			if err := os.RemoveAll(path); err != nil {
				return err
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	if err := os.Mkdir(stage, 0700); err != nil {
		return err
	}
	if err := writeStorageJSON(filepath.Join(stage, "migration-owner.json"), map[string]any{"version": 2, "owner": "localclash-log-storage"}); err != nil {
		return err
	}
	floor := now.UTC().Add(-SummaryWindow).Truncate(time.Minute)
	if err := withManagedRoot(stage, p, true, func(s *store) error {
		if err := s.tx.Bucket(metaBucket).Put([]byte("storage_generation"), []byte(filepath.Base(stage)+now.Format(time.RFC3339Nano))); err != nil {
			return err
		}
		return s.tx.Bucket(metaBucket).Put([]byte("retired_before"), []byte(floor.Format(time.RFC3339Nano)))
	}); err != nil {
		return err
	}
	oldPath := filepath.Join(dir, "observations.db")
	if _, err := os.Stat(oldPath); err == nil {
		err = withStoreFile(dir, "observations.db", false, func(old *store) error {
			var minute time.Time
			var events []Event
			flush := func() error {
				if len(events) == 0 {
					return nil
				}
				if err := withManagedRoot(stage, p, true, func(s *store) error { _, err := s.append(events, nil); return err }); err != nil {
					return err
				}
				if !minute.Add(time.Minute).After(now.Add(-DetailWindow)) {
					var status StorageStatus
					if err := maintainRoot(dir, stage, p, minute.Add(time.Minute).Add(DetailWindow), &status); err != nil {
						return err
					}
				}
				events = nil
				return nil
			}
			if err := old.visit(floor, time.Time{}, func(e Event) error {
				at := e.At.UTC().Truncate(time.Minute)
				if !minute.IsZero() && !minute.Equal(at) {
					if err := flush(); err != nil {
						return err
					}
				}
				minute = at
				events = append(events, e)
				return nil
			}); err != nil {
				return err
			}
			if err := flush(); err != nil {
				return err
			}
			return withManagedRoot(stage, p, true, func(s *store) error {
				if old.lastPoll != nil {
					if err := s.checkpoint(*old.lastPoll); err != nil {
						return err
					}
				}
				return old.tx.Bucket(cursorBucket).ForEach(func(k, v []byte) error {
					if _, err := os.Stat(string(k)); errors.Is(err, os.ErrNotExist) {
						return nil
					} else if err != nil {
						return err
					}
					return s.tx.Bucket(cursorBucket).Put(k, v)
				})
			})
		})
		if err != nil {
			return fmt.Errorf("migrate observations (legacy source preserved): %w", err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	var status StorageStatus
	if err := maintainRoot(dir, stage, p, now, &status); err != nil {
		return err
	}
	if err := syncStorageDir(stage); err != nil {
		return err
	}
	if err := os.Rename(stage, root); err != nil {
		return err
	}
	if err := writeStorageJSON(filepath.Join(dir, "storage-layout.json"), map[string]int{"version": 2}); err != nil {
		return err
	}
	if err := os.Remove(oldPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return syncStorageDir(dir)
}
