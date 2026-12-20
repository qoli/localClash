package smartobserve

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestRelativeBandwidthRealPublisherInputs(t *testing.T) {
	dir := t.TempDir()
	appendRun := func(batch, firstSeq, ordinal uint64, exit string, bytes int64) {
		var windows []TrafficWindow
		for i := uint64(0); i < 10; i++ {
			w := trafficWindow(t, firstSeq+i, 0, bytes)
			w.FirstFlow, w.LastFlow = ordinal, ordinal
			windows = append(windows, w)
		}
		raw := scopedRewardPart(t, batch, 0, 1, "192.0.2.10", "www.figma.com", "tcp", "config", windows...)
		var e Event
		if err := json.Unmarshal([]byte(strings.TrimPrefix(raw, TrafficPrefix)), &e); err != nil {
			t.Fatal(err)
		}
		e.Traffic.Chains[0] = exit
		body, _ := json.Marshal(e)
		appendTraffic(t, dir, TrafficPrefix+string(body))
	}
	engine := new(AdviceEngine)
	identity := rewardIdentity()
	identity.CoreVersion = "test-core"
	score := func(seq uint64, exit string) float64 {
		now := trafficWindow(t, seq, 0, 1).At
		advice, err := engine.Update(dir, now)
		if err != nil {
			t.Fatal(err)
		}
		snapshot := advice.RelativeSnapshot(identity, 0)
		for _, e := range snapshot.Entries {
			if e.Chains[0] == exit {
				return e.Points
			}
		}
		t.Fatalf("missing scope for %s: %+v", exit, advice)
		return 0
	}
	appendRun(1, 1, 1, "slow", 200000)
	appendRun(2, 11, 2, "slow", 200000)
	if got := score(20, "slow"); got != 0 {
		t.Fatal(got)
	}
	appendRun(3, 21, 3, "fast", 2000000)
	appendRun(4, 31, 3, "fast", 2000000)
	if got := score(40, "fast"); got != 0 {
		t.Fatalf("one transport counted twice: %f", got)
	}
	appendRun(5, 41, 4, "fast", 2000000)
	if got := score(50, "fast"); got <= 0 || got >= 1 {
		t.Fatalf("invalid advantage %f", got)
	}
	if got := score(50, "slow"); got != 0 {
		t.Fatal(got)
	}
	appendRun(6, 51, 5, "fast", 150000)
	if got := score(60, "fast"); got != 0 {
		t.Fatalf("old peak survived degradation: %f", got)
	}
	a, err := engine.Update(dir, trafficWindow(t, 60, 0, 1).At.Add(33*time.Minute))
	if err != nil || len(a.RelativeSnapshot(identity, 0).Entries) != 0 {
		t.Fatal("expired scope", err)
	}
}
