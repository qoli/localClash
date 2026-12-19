package smartobserve

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"testing"
	"time"

	"localclash/internal/logarchive"
	"localclash/internal/smartexternal"
)

// Provide a read-only directory of complete, minute-aligned capture files.
// The test never prints payloads, endpoints or configuration identifiers.
func TestLiveReplayCapture(t *testing.T) {
	src := os.Getenv("LOCALCLASH_TEST_CAPTURE")
	if src == "" {
		t.Skip("requires an offline developer capture")
	}
	must := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	files, e := filepath.Glob(filepath.Join(src, "mihomo-*.jsonl"))
	must(e)
	var logs []logarchive.Record
	for _, f := range files {
		data, e := os.ReadFile(f)
		must(e)
		for _, line := range bytes.Split(data, []byte{'\n'}) {
			if len(line) > 0 {
				var r logarchive.Record
				must(json.Unmarshal(line, &r))
				logs = append(logs, r)
			}
		}
	}
	if len(logs) == 0 {
		t.Fatal("empty capture")
	}
	sort.SliceStable(logs, func(i, j int) bool { return logs[i].ReceivedAt.Before(logs[j].ReceivedAt) })
	now := logs[0].ReceivedAt.UTC().Truncate(time.Minute)
	dir, archive := t.TempDir(), t.TempDir()
	must(WriteStoragePolicy(dir, StoragePolicy{SchemaVersion: 1, DeveloperRaw: true, NormalBudget: DefaultStorageBudget}))
	must(PrepareStorage(dir, now))
	old := new(AdviceEngine)
	live := NewLiveWindow(LiveBudget)
	var peak int64
	var polls, positive, i int
	for i < len(logs) {
		now = now.Add(logarchive.SweepInterval)
		var input bytes.Buffer
		for i < len(logs) && logs[i].ReceivedAt.Before(now) {
			// A collector restart is a cold start. Give the reference engine
			// exactly the same evidence since that boundary.
			if logs[i].Kind == "gap" && logs[i].Reason == "collector_started_prior_coverage_unknown" {
				input.Reset()
				dir, archive = t.TempDir(), t.TempDir()
				must(WriteStoragePolicy(dir, StoragePolicy{SchemaVersion: 1, DeveloperRaw: true, NormalBudget: DefaultStorageBudget}))
				must(PrepareStorage(dir, logs[i].ReceivedAt))
				old = new(AdviceEngine)
				live = NewLiveWindow(LiveBudget)
				i++
				continue
			}
			live.Add(logs[i])
			must(json.NewEncoder(&input).Encode(logs[i]))
			i++
		}
		must(os.WriteFile(filepath.Join(archive, "mihomo-"+now.Format("20060102T1504Z-05")+".jsonl"), input.Bytes(), 0600))
		_, e = MaintainStorage(dir, now)
		must(e)
		_, e = Collect(dir, archive, now)
		must(e)
		want, e := old.Update(dir, now)
		must(e)
		got, e := live.Advice(now, nil)
		must(e)
		polls++
		if !reflect.DeepEqual(got.BandwidthRows, want.BandwidthRows) || !reflect.DeepEqual(got.TrafficGaps, want.TrafficGaps) {
			t.Fatalf("poll %d score mismatch: live %d, persisted %d", polls, len(got.BandwidthRows), len(want.BandwidthRows))
		}
		for _, row := range got.BandwidthRows {
			if row.Points > 0 {
				positive++
			}
		}
		if len(got.BandwidthRows) > 0 {
			c := smartexternal.Status{Identity: got.BandwidthRows[0].Identity, SupportsEvidenceScope: true, SupportsRequestPolicy: true, SupportsProofID: true}
			a, e := old.UpdateForController(dir, now, c)
			must(e)
			b, e := live.Advice(now, &c)
			must(e)
			if !reflect.DeepEqual(a.applySnapshot(c.Identity, 1, a.BandwidthRows), b.applySnapshot(c.Identity, 1, b.BandwidthRows)) {
				t.Fatalf("poll %d apply snapshot mismatch", polls)
			}
		}
		s := live.Stats(now)
		if s.Losses != 0 {
			t.Fatalf("poll %d lost evidence", polls)
		}
		peak = max(peak, s.Bytes)
	}
	t.Logf("records=%d polls=%d positive_rows=%d peak_charged_bytes=%d", len(logs), polls, positive, peak)
}
