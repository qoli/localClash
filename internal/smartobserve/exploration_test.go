package smartobserve

import (
	"encoding/json"
	"os"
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

func TestOrdinaryFallbackPreservesPreferredProofWithoutWinnerEntry(t *testing.T) {
	start := capabilityClock
	zero, total := int64(0), int64(52)
	proof := smartexternal.PreferredEvidence{EntryID: "preferred-id", Kind: unclassifiedSustained, SameSource: true, ScopeFactor: .5, EffectivePoints: .025}
	comparison := &smartexternal.SelectionComparison{PreferredEvidence: &proof, PreferredNode: "first", FallbackReason: "preferred_error", PreferredAttemptMS: &zero, FallbackElapsedMS: &zero, SelectionElapsedMS: &total}
	r := selectionTestReceiptAt(start, "example.org", comparison)
	r.Applied, r.WinnerRecheck, r.EntryID, r.EffectivePoints = false, "preferred_dial_fallback", "", 0
	record := selectionTestRecord(t, r, ExternalRewardPrefix, start)
	legacy := selectionTestReceiptAt(start.Add(time.Second), "other.example", &smartexternal.SelectionComparison{})
	legacy.Applied, legacy.WinnerRecheck = false, "preferred_dial_fallback"
	dir := writeDecisionArchive(t, []logarchive.Record{record, record, selectionTestRecord(t, legacy, ExternalRewardPrefix, legacy.At)})
	for _, rows := range []bool{true, false} {
		result, err := ReplayRewards(dir, "", ReplayOptions{IncludeRows: rows})
		if err != nil {
			t.Fatal(err)
		}
		d := result.OrdinaryDials["tcp"]
		if d == nil || d.Selections != 2 || d.Fallbacks != 2 || d.DuplicateReceipts != 1 || d.FallbackReasons["unknown"] != 1 || d.FallbackReasons["preferred_error"] != 1 || d.PreferredAttemptBeforeFallback.Samples != 1 || *d.FallbackStart.P50 != 0 || *d.FallbackSelection.P95 != total || result.SelectionOutcomes.AppliedReceipts != 0 || len(result.Exploration) != 0 {
			t.Fatalf("ordinary fallback %+v", d)
		}
		if rows {
			if len(result.OrdinaryFallbacks) != 2 {
				t.Fatal("lost unmatched fallback")
			}
			a := result.OrdinaryFallbacks[0].ExternalReward
			if a.EntryID != "" || a.EffectivePoints != 0 || a.SelectionComparison.PreferredEvidence == nil || *a.SelectionComparison.PreferredEvidence != proof {
				t.Fatal("winner and preferred evidence mixed")
			}
		} else if len(result.OrdinaryFallbacks) != 0 {
			t.Fatal("rows in summary")
		}
	}
}

func TestMaintainedRewardDialReceipts(t *testing.T) {
	path := os.Getenv("MIHOMO_TRIAL_RECEIPTS_FIXTURE")
	if path == "" {
		t.Skip("explicit maintained producer fixture not supplied")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var receipts []json.RawMessage
	if err = json.Unmarshal(raw, &receipts); err != nil {
		t.Fatal(err)
	}
	var records []logarchive.Record
	for _, v := range receipts {
		var header struct{ At time.Time }
		if err = json.Unmarshal(v, &header); err != nil {
			t.Fatal(err)
		}
		records = append(records, logarchive.Record{Kind: "log", ReceivedAt: header.At, Message: ExternalRewardPrefix + string(v)})
	}
	result, err := ReplayRewards(writeDecisionArchive(t, records), "", ReplayOptions{IncludeRows: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, stats := range []map[string]*DialStats{result.OrdinaryDials, result.Exploration} {
		for net, want := range map[string]int{"tcp": 6, "udp": 5} {
			d := stats[net]
			if d == nil || d.Selections != want || d.Fallbacks != want-1 || d.FallbackSelection.Samples != want-1 || d.FallbackStart.Samples != want-1 || d.PreferredSelection.Samples != 1 || d.FallbackReasons["unknown"] != 0 {
				t.Fatalf("%s: %+v", net, d)
			}
		}
	}
	if result.SelectionOutcomes.AppliedReceipts != 2 || len(result.OrdinaryFallbacks) != 9 {
		t.Fatal("unexpected ordinary attribution")
	}
	for network, n := range map[string]int{"tcp": 6, "udp": 5} {
		i := result.OrdinaryDials[network].Influence
		if i == nil || i.WeightSamples != n || i.RankChanges != n || i.ReuseSamples != n ||
			i.MaxNativeRank != 2 || i.MeanNativeGap <= 0 || i.LeadSamples != n || i.MeanNativeLead != i.MeanNativeGap || i.Discounted != 0 {
			t.Fatalf("%s producer influence: %+v", network, i)
		}
	}
	wait := result.Exploration["tcp"].TCPWaits[2000]
	if wait == nil || wait.Selections != 6 || wait.BudgetLimited != 6 || wait.RaceLosses != 1 ||
		len(result.Exploration["udp"].TCPWaits) != 0 {
		t.Fatalf("producer wait: %+v", wait)
	}
	for _, e := range result.OrdinaryFallbacks {
		a := e.ExternalReward
		p := a.SelectionComparison.PreferredEvidence
		if a.Applied || a.EffectivePoints != 0 || p == nil || p.Kind != unclassifiedSustained || p.EntryID != "scope" || p.ScopeFactor != .5 || !p.SameSource || p.SameHost || p.EffectivePoints <= 0 {
			t.Fatalf("bad preferred evidence %+v", p)
		}
	}
}

func TestReplayRankTimingAndUDPTrialIdentity(t *testing.T) {
	at := capabilityClock
	zero, slow := int64(0), int64(150)
	win := selectionTestReceiptAt(at, "download.example", &smartexternal.SelectionComparison{RankChanged: true, SelectionElapsedMS: &zero})
	alt := selectionTestReceiptAt(at.Add(time.Second), "download.example", &smartexternal.SelectionComparison{RankChanged: true, SelectionElapsedMS: &slow})
	alt.Applied, alt.WinnerRecheck = false, "preferred_dial_fallback"
	trial := selectionTestReceiptAt(at.Add(2*time.Second), "test.example", &smartexternal.SelectionComparison{Trial: true, UDPPreferredID: "endpoint1", UDPWinnerID: "endpoint1", UDPDeprioritized: 2})
	trial.Applied, trial.WinnerRecheck, trial.Network = false, "alternative_trial", "udp"
	var records []logarchive.Record
	for _, e := range []selectionTestReceipt{win, alt, win, trial, trial} {
		records = append(records, selectionTestRecord(t, e, ExternalRewardPrefix, e.At))
	}
	r, err := ReplayRewards(writeDecisionArchive(t, records), "", ReplayOptions{})
	if err != nil {
		t.Fatal(err)
	}
	b := r.OrdinaryDials["tcp"].RankChanged
	if b == nil || b.Selections != 2 || b.PreferredWins != 1 || b.PreferredShare != .5 || b.Elapsed.Samples != 2 || *b.Elapsed.P50 != 0 || *b.Elapsed.P95 != 150 || len(b.PreferredOutcomes) != 2 || b.PreferredOutcomes[0].Unknown != 1 {
		t.Fatalf("rank %+v", b)
	}
	d := r.Exploration["udp"]
	if d == nil || d.UDPIdentified != 1 || d.UDPDeferred != 1 || d.RankChanged != nil || d.RankUnchanged != nil {
		t.Fatal(d)
	}
}

func TestReplayUDPOrderAndLatency(t *testing.T) {
	var records []logarchive.Record
	add := func(minute int, ms int64, before, reason string) selectionTestReceipt {
		at := capabilityClock.Add(time.Duration(minute) * time.Minute)
		c := &smartexternal.SelectionComparison{Trial: true, UDPPreferredID: "p", UDPWinnerID: "p", PreferredAttemptMS: &ms, FallbackReason: reason}
		if before != "" {
			c.UDPFirstBeforeID = before
			c.UDPDeprioritized = 2
		}
		r := selectionTestReceiptAt(at, "test.example", c)
		r.Applied, r.WinnerRecheck, r.Network = false, "alternative_trial", "udp"
		if reason != "" {
			r.WinnerRecheck = "preferred_dial_fallback"
			c.UDPWinnerID = "other"
		}
		return r
	}
	store := func(r selectionTestReceipt) {
		records = append(records, selectionTestRecord(t, r, ExternalRewardPrefix, r.At))
	}
	// Out of order and across a configuration reload. Compare against the
	// preferred ID, even when the fallback winner equals the old first choice.
	changed := add(5, 500, "other", "preferred_attempt_timeout")
	changed.ConfigurationID = "new"
	store(changed)
	store(changed)
	store(add(0, 450, "", ""))
	store(add(1, 490, "", ""))
	store(add(2, 10, "", ""))
	store(add(3, 500, "", "preferred_attempt_timeout"))
	store(add(4, 470, "p", ""))
	legacy := add(6, 490, "", "")
	legacy.SelectionComparison.UDPDeprioritized = 1
	store(legacy)
	isolated := add(7, 450, "", "")
	isolated.RuntimeID = "different"
	store(isolated)
	isolated.RuntimeID = "runtime"
	isolated.Chains = []string{"exit", "different"}
	store(isolated)
	isolated.Chains = []string{"exit", "smart"}
	isolated.SelectionComparison.UDPPreferredID = "different"
	isolated.SelectionComparison.UDPWinnerID = "different"
	store(isolated)
	// At this instant the last timeout is exactly two hours old.
	store(add(125, 460, "", ""))
	result, err := ReplayRewards(writeDecisionArchive(t, records), "", ReplayOptions{})
	if err != nil {
		t.Fatal(err)
	}
	d := result.Exploration["udp"]
	if d == nil || d.UDPDeferred != 3 || d.DuplicateReceipts != 1 || d.UDPOrder == nil || *d.UDPOrder != (UDPOrderStats{Changed: 1, Unchanged: 1, Unknown: 1, ChangedFallbacks: 1}) {
		t.Fatalf("order %+v", d)
	}
	if len(d.UDPLatency) != 2 {
		t.Fatal(d.UDPLatency)
	}
	for i, s := range d.UDPLatency {
		if s.Endpoints != 1 || s.PreferredWins != 2+i || s.Timeouts != 1 || s.OtherFallbacks != 0 || s.Success.Samples != 2+i || *s.Success.P50 != 470 || *s.Success.P95 != 490 {
			t.Fatalf("shadow %+v", s)
		}
	}
}

func TestUDPLatencyUsesOnlyEarlierMeasuredWins(t *testing.T) {
	slow, zero := int64(450), int64(0)
	at := capabilityClock
	rows := []udpAttempt{
		{at: at, timeout: true, fallback: true}, {at: at, elapsed: &slow}, {at: at, elapsed: &slow}, {at: at},
		{at: at.Add(time.Second), elapsed: &zero}, {at: at.Add(time.Second), elapsed: &zero},
		{at: at.Add(2 * time.Second), elapsed: &slow},
		{at: at.Add(3 * time.Second), fallback: true},
	}
	s := summarizeUDPLatency(map[udpEndpoint][]udpAttempt{{}: rows})[0]
	if s.PreferredWins != 0 || s.Timeouts != 0 || s.OtherFallbacks != 1 {
		t.Fatal(s)
	}
}
