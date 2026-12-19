package smartobserve

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"time"

	"localclash/internal/logarchive"
	"localclash/internal/smartexternal"
)

const LiveBudget int64 = 64 << 20
const liveHorizon = smartexternal.Lifetime + logarchive.SweepInterval

type liveBatch struct {
	parts  map[uint64]Event
	latest time.Time
	charge int64
}
type withdrawal struct {
	identity smartexternal.Identity
	value    smartexternal.Revocation
	seen     time.Time
	charge   int64
}

// LiveWindow owns only immutable scoring inputs. No archive cursor or Dev lock
// participates in ingestion. Expiration is per batch, never per fragment.
type LiveWindow struct {
	mu                             sync.Mutex
	resolver                       serviceResolver
	resolverErr                    error
	batches                        map[string]*liveBatch
	withdrawals                    map[string]withdrawal
	used, limit                    int64
	nextSweep, lastTraffic, lostAt time.Time
	disconnected                   bool
	losses                         uint64
}

func NewLiveWindow(limit int64) *LiveWindow {
	return &LiveWindow{limit: limit, batches: make(map[string]*liveBatch), withdrawals: make(map[string]withdrawal)}
}

func (w *LiveWindow) expire(now time.Time) {
	cutoff := now.Add(-liveHorizon)
	for k, b := range w.batches {
		if b.latest.Before(cutoff) {
			delete(w.batches, k)
			w.used -= b.charge
		}
	}
	for k, v := range w.withdrawals {
		if v.value.At.Before(cutoff) {
			delete(w.withdrawals, k)
			w.used -= v.charge
		}
	}
	w.nextSweep = now.Add(time.Second)
}

// After an unknown withdrawal or overflow, discard stale positives rather
// than retaining evidence across a hole in the stream.
func (w *LiveWindow) lose(now time.Time) {
	clear(w.batches)
	clear(w.withdrawals)
	w.used = 0
	w.losses++
	w.lostAt = now
	w.lastTraffic = time.Time{}
}

func (w *LiveWindow) Add(r logarchive.Record) {
	now := r.ReceivedAt
	if r.Kind != "log" {
		w.mu.Lock()
		defer w.mu.Unlock()
		if r.Kind == "gap" {
			w.lose(now)
			w.disconnected = true
		}
		if r.Kind == "state" && r.Reason == "stream_reconnected" {
			w.disconnected = false
		}
		return
	}
	var e *Event
	var err error
	switch {
	case strings.HasPrefix(r.Message, TrafficPrefix):
		e, err = parseTraffic(strings.TrimPrefix(r.Message, TrafficPrefix), now, "live")
	case strings.HasPrefix(r.Message, ExternalRewardPrefix):
		if !strings.Contains(r.Message, "external_reward_revoked") && !strings.Contains(r.Message, "external_reward_revalidated") {
			return
		}
		e, err = parseExternalReward(strings.TrimPrefix(r.Message, ExternalRewardPrefix), now, "live")
		if err == nil && e.Revocation == nil {
			return
		}
	default:
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if err != nil {
		w.lose(now)
		return
	}
	if !now.Before(w.nextSweep) {
		w.expire(now)
	}
	// Charge retained strings, slice backing arrays and map/struct overhead.
	// This is a window budget, not a limit on transient scoring work or Go RSS.
	cost := int64(2048 + 2*len(r.Message))
	if e.Revocation != nil {
		v := *e.Revocation
		if v.At.After(now.Add(liveHorizon)) {
			w.lose(now)
			return
		}
		if v.At.Before(now.Add(-liveHorizon)) {
			return
		}
		id := smartexternal.Identity{RuntimeID: e.RuntimeID, ConfigurationID: e.ConfigurationID, CoreVersion: e.CoreVersion}
		k := indexTime(v.At) + "/" + revocationKey(id, v)
		old, exists := w.withdrawals[k]
		if exists && e.At.Before(old.seen) {
			return
		}
		if w.used-old.charge+cost > w.limit {
			w.lose(now)
			return
		}
		w.used += cost - old.charge
		w.withdrawals[k] = withdrawal{id, v, e.At, cost}
		return
	}
	t := e.Traffic
	cost += int64(cap(t.Windows)*128 + cap(t.Chains)*16)
	key := trafficBatchKey(*e)
	if w.used+cost > w.limit {
		w.expire(now)
	}
	b := w.batches[key]
	if b == nil {
		b = &liveBatch{parts: map[uint64]Event{}}
	}
	if old, ok := b.parts[t.PartIndex]; ok {
		if digest([]any{old.SourceIP, old.Destination, old.Network, old.CoreVersion, old.Traffic}) != digest([]any{e.SourceIP, e.Destination, e.Network, e.CoreVersion, t}) {
			w.lose(now)
		}
		return
	}
	if w.used+cost > w.limit {
		w.lose(now)
		return
	}
	if e.At.After(now.Add(liveHorizon)) {
		w.lose(now)
		return
	}
	if e.At.After(b.latest) {
		b.latest = e.At
	}
	for _, v := range t.Windows {
		if v.At.After(now.Add(liveHorizon)) {
			w.lose(now)
			return
		}
		if v.At.After(b.latest) {
			b.latest = v.At
		}
	}
	b.parts[t.PartIndex] = *e
	b.charge += cost
	w.used += cost
	w.batches[key] = b
	w.lastTraffic = now
}

func (w *LiveWindow) snapshot(now time.Time) (map[string][]Event, map[smartexternal.Identity][]smartexternal.Revocation) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.expire(now)
	batches := make(map[string][]Event, len(w.batches))
	for k, b := range w.batches {
		parts := make([]Event, 0, len(b.parts))
		for _, e := range b.parts {
			parts = append(parts, e)
		}
		batches[k] = parts
	}
	revoked := map[smartexternal.Identity][]smartexternal.Revocation{}
	for _, v := range w.withdrawals {
		if !v.value.At.After(now) {
			revoked[v.identity] = append(revoked[v.identity], v.value)
		}
	}
	return batches, revoked
}

// WatchServices refreshes optional domain mappings outside ingestion and
// publication. Keep the last known mapping on a storage I/O error. Invalid
// mappings still fail closed, as in offline scoring.
func (w *LiveWindow) WatchServices(ctx context.Context, dir string, period time.Duration) {
	tick := time.NewTicker(period)
	defer tick.Stop()
	for {
		resolver, err := loadServiceResolver(dir)
		var pathErr *os.PathError
		if !errors.As(err, &pathErr) {
			w.mu.Lock()
			w.resolver, w.resolverErr = resolver, err
			w.mu.Unlock()
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (w *LiveWindow) Advice(now time.Time, controller *smartexternal.Status) (AdviceResult, error) {
	w.mu.Lock()
	resolver, err := w.resolver, w.resolverErr
	w.mu.Unlock()
	if err != nil {
		return AdviceResult{}, err
	}
	batches, revoked := w.snapshot(now)
	return scoreAdvice(batches, resolver, now, controller, revoked, len(batches)), nil
}

type LiveStats struct {
	State      string `json:"scoring_state"`
	Bytes      int64  `json:"scoring_memory_bytes"`
	Incomplete int    `json:"incomplete_batches"`
	Losses     uint64 `json:"scoring_gaps"`
}

func (w *LiveWindow) Stats(now time.Time) LiveStats {
	batches, _ := w.snapshot(now)
	s := LiveStats{State: "healthy"}
	for _, parts := range batches {
		if !completeRewardBatch(parts) {
			s.Incomplete++
		}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	s.Bytes = w.used
	s.Losses = w.losses
	switch {
	case w.disconnected || s.Incomplete > 0 || now.Sub(w.lostAt) < liveHorizon:
		s.State = "degraded"
	case w.lastTraffic.IsZero() || len(batches) == 0:
		s.State = "warming"
	case now.Sub(w.lastTraffic) > 2*logarchive.SweepInterval:
		s.State = "degraded"
	}
	return s
}
