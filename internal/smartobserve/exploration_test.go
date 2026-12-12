package smartobserve

import (
	"testing"
	"time"

	"localclash/internal/logarchive"
	"localclash/internal/smartexternal"
)

func TestTrialTimingAndFallbackByNetwork(t *testing.T) {
	start := capabilityClock
	var records []logarchive.Record
	for i, reason := range []string{"preferred_error", "preferred_race_lost", "", "preferred_cooldown", "preferred_attempt_timeout", "preferred_canceled", "new_reason", "success", "ordinary", "preferred_request_error"} {
		at := start.Add(time.Duration(i) * time.Second)
		zero, elapsed, wait := int64(0), int64(i*10+2), int64(i)
		c := &smartexternal.SelectionComparison{Trial: true, PreferredNode: "other", FallbackReason: reason, SelectionElapsedMS: &elapsed, FallbackElapsedMS: &wait, PreferredAttemptMS: &zero}
		r := selectionTestReceiptAt(at, "example.org", c)
		r.Applied, r.WinnerRecheck = false, "preferred_dial_fallback"
		if i >= 3 {
			r.Network = "udp"
		}
		switch reason {
		case "preferred_race_lost":
			c.PreferredAttemptMS = nil
		case "":
			c.SelectionElapsedMS, c.PreferredAttemptMS, c.FallbackElapsedMS = nil, nil, nil
		case "success":
			r.WinnerRecheck = "alternative_trial"
			c.FallbackReason = ""
			c.SelectionElapsedMS = &zero
		case "ordinary":
			c.Trial = false
		}
		record := selectionTestRecord(t, r, ExternalRewardPrefix, at)
		records = append(records, record)
		if i == 1 {
			records = append(records, record)
		}
	}
	dir := writeDecisionArchive(t, records)
	r, err := ReplayRewards(dir, "", ReplayOptions{Since: start, Until: start.Add(time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	tcp, udp := r.Exploration["tcp"], r.Exploration["udp"]
	if tcp == nil || udp == nil || tcp.Selections != 3 || tcp.Fallbacks != 3 || tcp.DuplicateReceipts != 1 || tcp.FallbackReasons["preferred_error"] != 1 || tcp.FallbackReasons["preferred_race_lost"] != 1 || tcp.FallbackReasons["unknown"] != 1 {
		t.Fatal(tcp)
	}
	if tcp.FallbackSelection.Samples != 2 || *tcp.FallbackSelection.P50 != 2 || *tcp.FallbackSelection.P95 != 12 || tcp.PreferredAttemptBeforeFallback.Samples != 1 || *tcp.PreferredAttemptBeforeFallback.P95 != 0 || tcp.PreferredSelection.P50 != nil {
		t.Fatal(tcp)
	}
	if udp.Selections != 6 || udp.Fallbacks != 5 || udp.FallbackReasons["preferred_request_error"] != 1 || udp.FallbackReasons["unknown"] != 1 || udp.FallbackStart.Samples != 5 || *udp.FallbackStart.P95 != 9 || *udp.PreferredSelection.P50 != 0 || r.SelectionOutcomes.AppliedReceipts != 0 {
		t.Fatal(udp)
	}
}
