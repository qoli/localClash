package smartobserve

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"localclash/internal/smartexternal"
)

func TestSelectionComparisonSurvivesArchiveCollection(t *testing.T) {
	archive, dir := t.TempDir(), t.TempDir()
	now := timestamp(t, "2026-12-09T06:23:46.229476253+08:00")
	comparison := smartexternal.SelectionComparison{
		CacheState: "reusable", CachedNode: "a",
		UnweightedFirst: "a", WeightedFirst: "b", RankChanged: true,
		PreferredNode: "b", NativePreferenceChange: "changed",
	}
	for i := 0; i < 2; i++ {
		at := now.Add(time.Duration(i) * time.Second)
		payload := map[string]any{"schema_version": 1, "event": "external_reward_selected", "at": at,
			"runtime_id": "r", "configuration_id": "config", "core_version": "smart-test",
			"destination": "service.example", "network": "tcp", "chains": []string{"b", "group"},
			"applied": true, "winner_recheck": "relative_advantage"}
		if i == 1 {
			payload["selection_comparison"] = comparison
		}
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		writeArchive(t, archive, "mihomo-20261208T2223Z-receipts.jsonl", map[string]any{"received_at": at, "kind": "log", "message": ExternalRewardPrefix + string(raw)})
	}
	if n, err := Collect(dir, archive, now.Add(time.Minute)); err != nil || n != 2 {
		t.Fatalf("collect: %d, %v", n, err)
	}
	r, err := Query(dir, Filter{IncludeEvents: true}, now.Add(time.Minute))
	if err != nil || len(r.Events) != 2 {
		t.Fatalf("events: %d, %v", len(r.Events), err)
	}
	for _, e := range r.Events {
		if e.ExternalReward == nil {
			t.Fatal("missing receipt")
		}
		var want *smartexternal.SelectionComparison
		if e.At.After(now) {
			want = &comparison
		}
		if !reflect.DeepEqual(e.ExternalReward.SelectionComparison, want) {
			t.Fatalf("at %s: %+v", e.At, e.ExternalReward.SelectionComparison)
		}
	}
}
