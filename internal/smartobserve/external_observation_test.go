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
	withPolicy := comparison
	withPolicy.FullRewardFirst = "c"
	nativeWithPolicy := withPolicy
	nativeWithPolicy.WeightedFirst = nativeWithPolicy.UnweightedFirst
	nativeWithPolicy.RankChanged = false
	nativeWithPolicy.PreferredNode = ""
	nativeWithPolicy.NativePreferenceChange = "not_applicable"
	for i := 0; i < 4; i++ {
		at := now.Add(time.Duration(i) * time.Second)
		payload := map[string]any{"schema_version": 1, "event": "external_reward_selected", "at": at,
			"runtime_id": "r", "configuration_id": "config", "core_version": "smart-test",
			"destination": "service.example", "network": "tcp", "chains": []string{"b", "group"},
			"applied": true, "winner_recheck": "relative_advantage"}
		switch i {
		case 1:
			payload["selection_comparison"] = comparison
		case 2:
			payload["selection_comparison"] = withPolicy
		case 3:
			payload["event"] = "external_reward_observed"
			payload["applied"] = false
			payload["winner_recheck"] = "request_policy_native"
			payload["chains"] = []string{"group", "business"}
			payload["selection_comparison"] = nativeWithPolicy
		}
		if i >= 2 {
			payload["request_purpose"], payload["request_factor"] = "communication", .25
			payload["request_policy_version"] = smartexternal.RequestPolicyVersion
		}
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		writeArchive(t, archive, "mihomo-20261208T2223Z-receipts.jsonl", map[string]any{"received_at": at, "kind": "log", "message": ExternalRewardPrefix + string(raw)})
	}
	replay, err := ReplayRewards(archive, dir, ReplayOptions{})
	if err != nil || replay.RequestPolicyNative["communication"] != 1 || replay.SelectedReceipts != 3 || replay.SelectionOutcomes.AppliedReceipts != 3 {
		t.Fatalf("pre-dial observation counted as successful dial: %v %+v", err, replay)
	}
	if n, err := Collect(dir, archive, now.Add(time.Minute)); err != nil || n != 4 {
		t.Fatalf("collect: %d, %v", n, err)
	}
	r, err := Query(dir, Filter{IncludeEvents: true}, now.Add(time.Minute))
	if err != nil || len(r.Events) != 4 {
		t.Fatalf("events: %d, %v", len(r.Events), err)
	}
	for _, e := range r.Events {
		if e.ExternalReward == nil {
			t.Fatal("missing receipt")
		}
		var want *smartexternal.SelectionComparison
		switch e.At.Sub(now) {
		case time.Second:
			want = &comparison
		case 2 * time.Second:
			want = &withPolicy
		case 3 * time.Second:
			want = &nativeWithPolicy
		}
		if want == &nativeWithPolicy {
			receipt := e.ExternalReward
			if e.Event != "external_reward_observed" || receipt.Applied || receipt.EntryID != "" || receipt.DecisionEvidence != nil ||
				receipt.WinnerRecheck != "request_policy_native" || !reflect.DeepEqual(receipt.Chains, []string{"group", "business"}) {
				t.Fatalf("native comparison became a selected exit: %+v", e)
			}
		} else if e.Event != "external_reward_selected" || !e.ExternalReward.Applied {
			t.Fatalf("ordinary receipt changed: %+v", e)
		}
		if e.At.Sub(now) >= 2*time.Second {
			if e.ExternalReward.RequestPolicyVersion != smartexternal.RequestPolicyVersion || e.ExternalReward.RequestPurpose != "communication" ||
				e.ExternalReward.RequestFactor == nil || *e.ExternalReward.RequestFactor != .25 {
				t.Fatalf("purpose attribution lost: %+v", e.ExternalReward)
			}
		} else if e.ExternalReward.RequestFactor != nil || e.ExternalReward.RequestPolicyVersion != "" {
			t.Fatalf("legacy receipt gained a policy: %+v", e.ExternalReward)
		}
		if !reflect.DeepEqual(e.ExternalReward.SelectionComparison, want) {
			t.Fatalf("at %s: %+v", e.At, e.ExternalReward.SelectionComparison)
		}
	}
}
