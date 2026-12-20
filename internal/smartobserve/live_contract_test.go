package smartobserve

import (
	"testing"
	"time"

	"localclash/internal/logarchive"
	"localclash/internal/smartexternal"
)

// Compare externally meaningful scores and gaps with the persisted engine;
// storage-specific ingestion counters and event identifiers are excluded.
func TestLiveWindowMatchesPersistedAdvice(t *testing.T) {
	dir := t.TempDir()

	live := NewLiveWindow(8 << 20)
	old := new(AdviceEngine)
	w := trafficWindow(t, 1, 0, 20_000_000)
	part0 := scopedRewardPart(t, 1, 0, 2, "192.0.2.10", "www.figma.com", "tcp", "config", w)
	part1 := scopedRewardPart(t, 1, 1, 2, "192.0.2.10", "static.figma.com", "tcp", "config", trafficWindow(t, 1, 0, 10_000_000))
	add := func(msg string, at time.Time) {
		t.Helper()
		rec := logarchive.Record{Kind: "log", Message: msg, ReceivedAt: at}
		e, err := Parse(msg, at, "test", "")
		if err != nil || e == nil {
			t.Fatalf("parse: %v", err)
		}
		putStoredEvents(t, dir, *e)
		live.Add(rec)
	}
	check := func(at time.Time, state *smartexternal.Status) AdviceResult {
		t.Helper()
		var expected AdviceResult
		var err error
		if state == nil {
			expected, err = old.Update(dir, at)
		} else {
			expected, err = old.UpdateForController(dir, at, *state)
		}
		if err != nil {
			t.Fatal(err)
		}
		got, err := live.Advice(at, state)
		if err != nil {
			t.Fatal(err)
		}
		if len(got.Rows) != len(expected.Rows) || len(got.TrafficGaps) != len(expected.TrafficGaps) {
			t.Fatalf("at %v: live rows/gaps=%+v/%+v persisted=%+v/%+v", at, got.Rows, got.TrafficGaps, expected.Rows, expected.TrafficGaps)
		}
		for i := range expected.Rows {
			a, b := got.Rows[i], expected.Rows[i]
			if a.SourceIP != b.SourceIP || a.Points != b.Points || a.RawPoints != b.RawPoints || a.Eligibility != b.Eligibility || !a.EvidenceAt.Equal(b.EvidenceAt) || !a.ExpiresAt.Equal(b.ExpiresAt) {
				t.Fatalf("at %v: live=%+v persisted=%+v", at, a, b)
			}
		}
		return got
	}
	add(part0, w.At)
	check(w.At, nil)
	add(part0, w.At.Add(time.Millisecond)) // retransmission must not complete the batch
	check(w.At.Add(time.Millisecond), nil)
	add(part1, w.At.Add(time.Second))
	result := check(w.At.Add(time.Second), nil)
	if len(result.Rows) == 0 {
		t.Fatal("complete batch produced no advice")
	}
	row := result.Rows[0]
	state := smartexternal.Status{Identity: row.Identity, Revocations: []smartexternal.Revocation{{SourceIP: row.SourceIP, AddressFamily: "ipv4", Destination: "www.figma.com", Network: "tcp", Group: "smart", Node: "exit", At: w.At.Add(2 * time.Second), Until: w.At.Add(time.Minute), Reason: "confirmed"}}}
	check(w.At.Add(3*time.Second), &state)
	check(w.At.Add(20*time.Minute), nil)
	check(w.At.Add(33*time.Minute), nil)
}

func TestLiveRewardOriginalClock(t *testing.T) {
	live := NewLiveWindow(LiveBudget)
	w := trafficWindow(t, 1, 0, 20_000_000)
	msg := scopedRewardPart(t, 1, 0, 1, "192.0.2.10", "release-assets.githubusercontent.com", "tcp", "config", w)
	live.Add(logarchive.Record{Kind: "log", Message: msg, ReceivedAt: w.At.Add(30 * time.Second)})
	for _, age := range []time.Duration{5 * time.Minute, 20 * time.Minute, 33*time.Minute - time.Nanosecond, 33 * time.Minute} {
		now := w.At.Add(age)
		advice, err := live.Advice(now, nil)
		if err != nil {
			t.Fatal(err)
		}
		snap := advice.applySnapshot(smartexternal.Identity{RuntimeID: "runtime", ConfigurationID: "config", CoreVersion: "test-core"}, 0, advice.BandwidthRows)
		if age == 33*time.Minute {
			if len(snap.Entries) != 0 {
				t.Fatal("expired reward published")
			}
			continue
		}
		if len(snap.Entries) != 1 {
			t.Fatalf("age %v: missing live reward", age)
		}
		e := snap.Entries[0]
		if !e.EvidenceAt.Equal(w.At) || !e.ExpiresAt.Equal(w.At.Add(33*time.Minute)) || e.RawPoints <= 0 || e.Points < minimumBandwidthReward || age == 20*time.Minute && e.Points != e.RawPoints/2 {
			t.Fatalf("age %v: %+v", age, e)
		}
	}
}

func TestLiveSharedClocksRejectConflictingParts(t *testing.T) {
	live := NewLiveWindow(LiveBudget)
	w := trafficWindow(t, 1, 0, 20_000_000)
	for i := range 2 {
		w.Duration = (time.Second + time.Duration(i)*time.Millisecond).String()
		msg := scopedRewardPart(t, 1, uint64(i), 2, "192.0.2.10", "www.figma.com", "tcp", "config", w)
		live.Add(logarchive.Record{Kind: "log", Message: msg, ReceivedAt: w.At})
	}
	if live.Stats(w.At).Incomplete != 1 {
		t.Fatal("inconsistent clocks accepted")
	}
	a, err := live.Advice(w.At, nil)
	if err != nil || len(a.Rows) != 0 || len(a.TrafficGaps) != 1 {
		t.Fatalf("expected a batch gap: %v %+v", err, a)
	}
}
