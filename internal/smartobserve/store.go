package smartobserve

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"time"

	bolt "go.etcd.io/bbolt"
)

var eventBucket = []byte("events")
var timeBucket = []byte("by_time")
var cursorBucket = []byte("cursors")
var metaBucket = []byte("metadata")
var statusBucket = []byte("source_status")

type cursor struct {
	Path   string `json:"path"`
	Offset int64  `json:"offset"`
}
type Poll struct {
	At         time.Time `json:"at"`
	ArchiveDir string    `json:"archive_dir"`
}
type store struct {
	tx       *bolt.Tx
	lastPoll *Poll
}

// One transaction commits event IDs, the time index and source positions.
// Ingestion does not deserialize past event history into router memory.
func withStore(dir string, write bool, fn func(*store) error) error {
	if dir == "" {
		return errors.New("observation directory is required")
	}
	if write {
		if err := os.MkdirAll(dir, 0700); err != nil {
			return err
		}
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("observation store must be a real directory")
	}
	if write {
		if err := os.Chmod(dir, 0700); err != nil {
			return err
		}
	}
	path := filepath.Join(dir, "observations.db")
	existed := false
	if info, err := os.Lstat(path); err == nil {
		existed = true
		if !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
			return errors.New("observation database must be a regular 0600 file")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	db, err := bolt.Open(path, 0600, &bolt.Options{ReadOnly: !write})
	if err != nil {
		return fmt.Errorf("open observation database: %w", err)
	}
	defer db.Close()
	if write && !existed {
		if err := db.Update(func(tx *bolt.Tx) error {
			if tx.Bucket(metaBucket) != nil {
				return nil
			}
			for _, name := range [][]byte{eventBucket, timeBucket, cursorBucket, metaBucket, statusBucket} {
				if _, err := tx.CreateBucket(name); err != nil {
					return err
				}
			}
			return tx.Bucket(metaBucket).Put([]byte("schema_version"), []byte(strconv.Itoa(SchemaVersion)))
		}); err != nil {
			return err
		}
	}
	run := func(tx *bolt.Tx) error {
		if write {
			for _, name := range [][]byte{trafficBatchBucket, trafficTimeBucket, rewardChangeBucket, externalRevocationBucket} {
				if _, err := tx.CreateBucketIfNotExists(name); err != nil {
					return err
				}
			}
		}
		for _, name := range [][]byte{eventBucket, timeBucket, cursorBucket, metaBucket, statusBucket} {
			if tx.Bucket(name) == nil {
				return fmt.Errorf("observation database lacks bucket %s", name)
			}
		}
		if string(tx.Bucket(metaBucket).Get([]byte("schema_version"))) != strconv.Itoa(SchemaVersion) {
			return errors.New("unsupported observation database schema")
		}
		s := &store{tx: tx}
		if value := tx.Bucket(metaBucket).Get([]byte("last_poll")); value != nil {
			if err := json.Unmarshal(value, &s.lastPoll); err != nil {
				return err
			}
		}
		return fn(s)
	}
	if write {
		return db.Update(run)
	}
	return db.View(run)
}

func indexTime(at time.Time) string { return at.UTC().Format("2006-01-02T15:04:05.000000000Z") }

func (s *store) offset(path string) (int64, error) {
	value := s.tx.Bucket(cursorBucket).Get([]byte(path))
	if value == nil {
		return 0, nil
	}
	return strconv.ParseInt(string(value), 10, 64)
}

func (s *store) checkpoint(poll Poll) error {
	data, err := json.Marshal(poll)
	if err != nil {
		return err
	}
	return s.tx.Bucket(metaBucket).Put([]byte("last_poll"), data)
}

func (s *store) append(events []Event, position *cursor) (int, error) {
	added := 0
	for _, e := range events {
		if e.ID == "" || e.At.IsZero() || e.SchemaVersion != SchemaVersion {
			return added, errors.New("invalid observation record")
		}
		key := []byte(e.ID)
		if existing := s.tx.Bucket(eventBucket).Get(key); existing != nil {
			var old Event
			if err := json.Unmarshal(existing, &old); err != nil {
				return added, err
			}
			if e.Traffic != nil && digest([]any{old.SourceIP, old.Destination, old.Network, old.Traffic}) != digest([]any{e.SourceIP, e.Destination, e.Network, e.Traffic}) {
				return added, fmt.Errorf("conflicting traffic sample part %s", e.ID)
			}
			if old.CoreVersion != "" && e.CoreVersion != "" && old.CoreVersion != e.CoreVersion {
				return added, fmt.Errorf("conflicting core versions for observation %s", e.ID)
			}
			if old.CoreVersion != "" || e.CoreVersion == "" {
				continue
			}
			// A report can supply previously unknown per-event attribution.
			old.CoreVersion = e.CoreVersion
			missing := []string{}
			for _, field := range old.Missing {
				if field != "core_version" {
					missing = append(missing, field)
				}
			}
			old.Missing = missing
			e = old
		} else {
			added++
		}
		data, err := json.Marshal(e)
		if err != nil {
			return added, err
		}
		if err := s.tx.Bucket(eventBucket).Put(key, data); err != nil {
			return added, err
		}
		if err := s.tx.Bucket(timeBucket).Put([]byte(indexTime(e.At)+"/"+e.ID), key); err != nil {
			return added, err
		}
		if e.Traffic != nil {
			if err := s.indexTraffic(e); err != nil {
				return added, err
			}
		}
		if e.Revocation != nil {
			if err := s.indexExternalRevocation(e); err != nil {
				return added, err
			}
		}
		if e.Event == "coverage" || e.Event == "gap" || e.Event == "stream_state" {
			if err := s.tx.Bucket(statusBucket).Put(key, []byte{1}); err != nil {
				return added, err
			}
		}
	}
	if position != nil {
		if err := s.tx.Bucket(cursorBucket).Put([]byte(position.Path), []byte(strconv.FormatInt(position.Offset, 10))); err != nil {
			return added, err
		}
	}
	return added, nil
}

func (s *store) visitStatus(fn func(Event) error) error {
	return s.tx.Bucket(statusBucket).ForEach(func(key, _ []byte) error {
		var e Event
		if err := json.Unmarshal(s.tx.Bucket(eventBucket).Get(key), &e); err != nil {
			return err
		}
		return fn(e)
	})
}

func (s *store) visit(since, until time.Time, fn func(Event) error) error {
	c := s.tx.Bucket(timeBucket).Cursor()
	var key, value []byte
	if since.IsZero() {
		key, value = c.First()
	} else {
		key, value = c.Seek([]byte(indexTime(since)))
	}
	end := ""
	if !until.IsZero() {
		end = indexTime(until)
	}
	for ; key != nil; key, value = c.Next() {
		if end != "" && string(key) >= end {
			break
		}
		var e Event
		data := s.tx.Bucket(eventBucket).Get(value)
		if data == nil {
			return errors.New("observation time index references missing event")
		}
		if err := json.Unmarshal(data, &e); err != nil {
			return err
		}
		if err := fn(e); err != nil {
			return err
		}
	}
	return nil
}
