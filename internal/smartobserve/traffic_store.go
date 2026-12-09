package smartobserve

import (
	"bytes"
	"fmt"
	"sort"
	"time"
)

var trafficBatchBucket = []byte("traffic_batches")
var trafficTimeBucket = []byte("traffic_windows")
var rewardChangeBucket = []byte("reward_changes")

func trafficBatchKey(e Event) string {
	return fmt.Sprintf("%s/%020d/", e.Traffic.RuntimeID, e.Traffic.BatchSequence)
}

func (s *store) indexTraffic(e Event) error {
	key := trafficBatchKey(e)
	if err := s.tx.Bucket(rewardChangeBucket).Put([]byte(fmt.Sprintf("%020d/%s", s.tx.ID(), key)), []byte(key)); err != nil {
		return err
	}
	if err := s.tx.Bucket(trafficBatchBucket).Put([]byte(fmt.Sprintf("%s%020d", key, e.Traffic.PartIndex)), []byte(e.ID)); err != nil {
		return err
	}
	for _, w := range e.Traffic.Windows {
		if err := s.tx.Bucket(trafficTimeBucket).Put([]byte(indexTime(w.At)+"/"+key), []byte(key)); err != nil {
			return err
		}
	}
	// Empty heartbeats still establish batch continuity in a quiet runtime.
	return s.tx.Bucket(trafficTimeBucket).Put([]byte(indexTime(e.At)+"/"+key), []byte(key))
}

// Select by actual sample time, then load every part of each selected batch.
// A part with no windows inside the query may still contain a concurrent host
// or the evidence needed to detect a missing part. Old stores have no index.
func (s *store) visitTraffic(since, until time.Time, fn func([]Event) error) error {
	if s.managed != nil {
		batches := map[string][]Event{}
		for _, child := range s.children {
			if err := child.visitTraffic(since, until, func(events []Event) error {
				if len(events) > 0 {
					key := trafficBatchKey(events[0])
					batches[key] = append(batches[key], events...)
				}
				return nil
			}); err != nil {
				return err
			}
		}
		keys := make([]string, 0, len(batches))
		for key := range batches {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			if err := fn(batches[key]); err != nil {
				return err
			}
		}
		return nil
	}
	times, batches := s.tx.Bucket(trafficTimeBucket), s.tx.Bucket(trafficBatchBucket)
	if times == nil || batches == nil {
		return nil
	}
	keys := map[string]bool{}
	c := times.Cursor()
	k, v := c.First()
	if !since.IsZero() {
		k, v = c.Seek([]byte(indexTime(since)))
	}
	end := ""
	if !until.IsZero() {
		end = indexTime(until)
	}
	for ; k != nil && (end == "" || string(k) < end); k, v = c.Next() {
		keys[string(v)] = true
	}
	ordered := make([]string, 0, len(keys))
	for key := range keys {
		ordered = append(ordered, key)
	}
	sort.Strings(ordered)
	for _, key := range ordered {
		var events []Event
		c := batches.Cursor()
		for k, v := c.Seek([]byte(key)); k != nil && bytes.HasPrefix(k, []byte(key)); k, v = c.Next() {
			if s.live != nil && !s.live(string(v)) {
				continue
			}
			var e Event
			if err := decodeStoredEvent(s.tx.Bucket(eventBucket).Get(v), &e); err != nil {
				return err
			}
			events = append(events, e)
		}
		if err := fn(events); err != nil {
			return err
		}
	}
	return nil
}
