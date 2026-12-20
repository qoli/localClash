package smartobserve

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"
)

var capabilityClock = time.Date(2026, 12, 11, 2, 30, 0, 123456789, time.UTC)

func capabilityResult(t *testing.T, events []Event, in shadowInputs, at time.Time) CapabilityScoring {
	t.Helper()
	q, err := buildShadowQuality(events, nil, nil, in, Filter{}, at)
	if err != nil {
		t.Fatal(err)
	}
	if q.CapabilityScoring.Mode != "offline_shadow_only" || q.CapabilityScoring.PublishesToSmart {
		t.Fatal("shadow calculation became publishable")
	}
	return q.CapabilityScoring
}

func capabilityScope() DeliveryScope {
	return shadowDemand("scope", capabilityClock).Scope
}

func highBandwidthEvent(t *testing.T, host string) Event {
	t.Helper()
	return shadowTestPart(t, 1, 0, 1, host, "192.0.2.1", "tcp", []string{"exit", "smart"}, shadowWindowAt(capabilityClock, 1, 20_000_000, 1))
}

func TestScoringRolesRemainSeparateFromLegacyWorkloadAndExplicitEmpty(t *testing.T) {
	in := shadowTestInputs(t)
	counts := map[ScoringRole]int{}
	for _, r := range in.roles.Rules {
		for _, role := range r.ScoringRoles {
			counts[role]++
		}
	}
	if counts[ScoreBandwidth] != 11 || counts[ScoreStability] != 8 || counts[ScoreResponsiveness] != 3 {
		t.Fatal(counts)
	}
	if got := in.roles.match("ws.chatgpt.com"); got.Role != "control" || !slices.Contains(got.ScoringRoles, ScoreStability) {
		t.Fatal(got)
	}
	for _, h := range []string{"chatgpt.com", "raw.githubusercontent.com", "evilgooglevideo.com", "api.telegram.org"} {
		if len(in.roles.match(h).ScoringRoles) != 0 {
			t.Fatal("mixed workload silently became a judge", h)
		}
	}
	p := HostRolePolicy{SchemaVersion: 1, Version: "old-table", Rules: []HostRoleRule{{ID: "old", Host: "asset.test", Match: "exact", Role: "artifact_download", Reason: "old hint"}}}
	if err := validateHostRoles(&p); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(p.match("asset.test").ScoringRoles, ScoreBandwidth) {
		t.Fatal("legacy table lost interpretation")
	}
	p.Rules[0].ScoringRoles = []ScoringRole{}
	raw, _ := json.Marshal(p)
	var roundtrip HostRolePolicy
	if err := json.Unmarshal(raw, &roundtrip); err != nil {
		t.Fatal(err)
	}
	if err := validateHostRoles(&roundtrip); err != nil {
		t.Fatal(err)
	}
	if len(roundtrip.match("asset.test").ScoringRoles) != 0 {
		t.Fatal("explicit empty roles became default bandwidth")
	}
	for _, roles := range [][]ScoringRole{{"media_segment"}, {ScoreBandwidth, ScoreBandwidth}} {
		p.Rules[0].ScoringRoles = roles
		if validateHostRoles(&p) == nil {
			t.Fatal("invalid capability accepted", roles)
		}
	}
}

func TestBandwidthAbsoluteFloorNormalizationAndBounds(t *testing.T) {
	for _, tc := range []struct {
		name     string
		bytes    int64
		duration time.Duration
		want     float64
	}{
		{"slow-relative-advantage", 3869, time.Second, 0},
		{"many-slow-bytes", 2_000_000, 10 * time.Second, 0},
		{"tiny-tail", 100_000, time.Millisecond, 0},
		{"one-megabyte-tail", 1_000_000, time.Millisecond, 0},
		{"one-fast-delivery", 20_000_000, time.Second, 30},
		{"extremely-fast-is-bounded", 2_000_000_000, time.Second, 30},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := shadowTestInputs(t)
			e := highBandwidthEvent(t, "release-assets.githubusercontent.com")
			e.Traffic.Windows[0].Download = tc.bytes
			e.Traffic.Windows[0].Duration = tc.duration.String()
			e.Traffic.Windows[0].Start = e.At.Add(-tc.duration)
			q := capabilityResult(t, []Event{e}, in, e.At)
			// Source evidence cannot be used before its receipt.
			if len(q.Rows) != 0 {
				t.Fatal("future receipt used")
			}
			q = capabilityResult(t, []Event{e}, in, e.ReceivedAt)
			want := tc.want * math.Exp2(-.001/1200)
			if len(q.Rows) != 1 || math.Abs(q.Rows[0].NetPoints-want) > 1e-9 {
				t.Fatalf("got %+v want %f", q.Rows, want)
			}
		})
	}
}

func TestScoreKeyExcludesEvidenceHostSourceAndServiceButSeparatesNetworkAndChains(t *testing.T) {
	in := shadowTestInputs(t)
	a := highBandwidthEvent(t, "release-assets.githubusercontent.com")
	b := shadowTestPart(t, 2, 0, 1, "static.figma.com", "192.0.2.2", "tcp", a.Traffic.Chains, shadowWindowAt(capabilityClock.Add(time.Second), 2, 20_000_000, 2))
	c := shadowTestPart(t, 3, 0, 1, "static.figma.com", "192.0.2.2", "udp", a.Traffic.Chains, shadowWindowAt(capabilityClock.Add(2*time.Second), 3, 20_000_000, 3))
	d := shadowTestPart(t, 4, 0, 1, "static.figma.com", "192.0.2.2", "tcp", []string{"other", "smart"}, shadowWindowAt(capabilityClock.Add(3*time.Second), 4, 20_000_000, 4))
	q := capabilityResult(t, []Event{a, b, c, d}, in, d.ReceivedAt)
	if len(q.Rows) != 3 {
		t.Fatal("score attached to host/source/service or merged paths", q.Rows)
	}
	for _, r := range q.Rows {
		if r.NetPoints > 30 {
			t.Fatal("multiple windows/hosts accumulated confidence", r)
		}
	}
}

func TestUnknownJudgeRetainsHostScopeAndExplicitExclusionReason(t *testing.T) {
	in := shadowTestInputs(t)
	e := highBandwidthEvent(t, "unknown.example")
	q := capabilityResult(t, []Event{e}, in, e.ReceivedAt)
	if len(q.Rows) != 1 || len(q.Rows[0].ObservedJudges) != 1 || q.Rows[0].ObservedJudges[0].Hosts[0].Host != e.Destination || q.Rows[0].ObservedJudges[0].Scope.SourceIP != e.SourceIP {
		t.Fatal("unqualified host lost provenance", q.Rows)
	}
	for _, role := range q.Rows[0].Roles {
		if !slices.Contains(role.Reasons, "no_observed_host_qualified_for_scoring_role") {
			t.Fatal("unqualified host unexplained", role)
		}
	}
	e.Destination = "ws.chatgpt.com"
	q = capabilityResult(t, []Event{e}, in, e.ReceivedAt)
	for _, role := range q.Rows[0].Roles {
		if role.Role == ScoreStability && !slices.Contains(role.Reasons, "missing_matched_expected_response_evidence") {
			t.Fatal("missing paired replies unexplained", role)
		}
	}
}

func TestBandwidthAcceptsMonotonicWallClockSlewButRejectsClockSteps(t *testing.T) {
	in := shadowTestInputs(t)
	e := highBandwidthEvent(t, "static.figma.com")
	e.Traffic.Windows[0].Duration = "1.000000292s"
	q := capabilityResult(t, []Event{e}, in, e.ReceivedAt)
	if q.Rows[0].NetPoints < 29.99 {
		t.Fatal("normal monotonic/wall slew lost high-bandwidth evidence", q.Rows[0])
	}
	e.Traffic.Windows[0].Duration = "2s"
	q = capabilityResult(t, []Event{e}, in, e.ReceivedAt)
	if q.Rows[0].NetPoints != 0 {
		t.Fatal("inconsistent clock step became bandwidth proof", q.Rows[0])
	}
}

func TestHeartbeatCannotRenewBandwidthAndExpiredEvidenceCannotRevive(t *testing.T) {
	in := shadowTestInputs(t)
	a := highBandwidthEvent(t, "static.figma.com")
	b := shadowTestPart(t, 2, 0, 1, "static.figma.com", a.SourceIP, "tcp", a.Traffic.Chains, shadowWindowAt(capabilityClock.Add(2*time.Minute), 121, 500, 1))
	q := capabilityResult(t, []Event{a, b}, in, capabilityClock.Add(20*time.Minute))
	if math.Abs(q.Rows[0].NetPoints-15) > 1e-9 {
		t.Fatal(q.Rows[0])
	}
	q = capabilityResult(t, []Event{a, b}, in, capabilityClock.Add(33*time.Minute))
	if q.Rows[0].NetPoints != 0 {
		t.Fatal("heartbeat extended high delivery", q.Rows[0])
	}
}

func TestDirectAndLoopbackCannotRewardProxy(t *testing.T) {
	in := shadowTestInputs(t)
	for _, tc := range []struct {
		source string
		chain  []string
	}{{"192.0.2.1", []string{"DIRECT", "service"}}, {"127.0.0.1", []string{"exit", "smart"}}} {
		e := highBandwidthEvent(t, "static.figma.com")
		e.SourceIP, e.Traffic.Chains = tc.source, tc.chain
		q := capabilityResult(t, []Event{e}, in, e.ReceivedAt)
		if q.Rows[0].NetPoints != 0 {
			t.Fatal(q.Rows[0])
		}
	}
}

func TestOnlyVerifiedIndependentContentTasksCanIncreaseConfidence(t *testing.T) {
	in := shadowTestInputs(t)
	d := shadowDemand("task-a", capabilityClock)
	d.Host = "static.figma.com"
	d.StartedAt = capabilityClock.Add(-time.Second)
	d.Deadline = capabilityClock.Add(time.Second)
	d.ObservedAt, d.ReceivedAt = capabilityClock, capabilityClock
	completed := capabilityClock
	bytes := int64(20_000_000)
	d.CompletedAt, d.FinalContentBytes, d.ExpectedContentBytes = &completed, &bytes, &bytes
	d.ContentBytesByDeadline = nil
	in.demands = []DeliveryDemand{d, d}
	one := capabilityResult(t, nil, in, capabilityClock)
	if len(one.Rows) != 1 || one.Rows[0].NetPoints <= 29 || one.Rows[0].NetPoints > 30 {
		t.Fatal(one.Rows)
	}
	d2 := d
	d2.TaskID = "task-b"
	in.demands = append(in.demands, d2)
	two := capabilityResult(t, nil, in, capabilityClock)
	if math.Abs(two.Rows[0].NetPoints-2*one.Rows[0].NetPoints) > 1e-9 {
		t.Fatal("distinct verified tasks did not strengthen confidence", two.Rows)
	}
}

func TestHostLimitedDeficitWithdrawsOldEvidenceWithoutCondemningOtherHost(t *testing.T) {
	in := shadowTestInputs(t)
	a := highBandwidthEvent(t, "static.figma.com")
	d := shadowDemand("failed", capabilityClock.Add(5*time.Second))
	d.Host = "static.figma.com"
	d.Scope = DeliveryScope{Identity: capabilityScope().Identity, SourceIP: a.SourceIP, Service: "figma.com", Network: "tcp", AddressFamily: "ipv4", Chains: a.Traffic.Chains}
	// Match the actual identity produced by the traffic fixture.
	d.Scope.RuntimeID, d.Scope.ConfigurationID, d.Scope.CoreVersion = "runtime", "configuration", a.CoreVersion
	in.demands = []DeliveryDemand{d}
	when := d.ReceivedAt
	q := capabilityResult(t, []Event{a}, in, when)
	if q.Rows[0].NetPoints != 0 {
		t.Fatal("old high proof survived an attributed same-host deficit", q.Rows[0])
	}
	when = capabilityClock.Add(6 * time.Minute)
	q = capabilityResult(t, []Event{a}, in, when)
	for _, p := range q.Rows[0].Evidence {
		if p.RawPoints > 0 && len(p.InvalidatedBy) == 0 {
			t.Fatal("invalidated proof revived", p)
		}
	}
	b := shadowTestPart(t, 2, 0, 1, "release-assets.githubusercontent.com", a.SourceIP, "tcp", a.Traffic.Chains, shadowWindowAt(capabilityClock.Add(time.Second), 2, 20_000_000, 2))
	q = capabilityResult(t, []Event{a, b}, in, d.ReceivedAt)
	if q.Rows[0].NetPoints <= 0 || q.Rows[0].NegativePoints != 0 {
		t.Fatal("one-host failure deducted from unrelated evidence", q.Rows[0])
	}
}

func responseTestRecord(id, host string, at time.Time) ResponseEvidence {
	scope := capabilityScope()
	paired := at.Add(100 * time.Millisecond)
	return ResponseEvidence{SchemaVersion: 1, Reporter: "endpoint-test", RequestID: id, Scope: scope, Host: host, RequestClass: "echo", SentAt: at, Deadline: at.Add(time.Second), ReplyAt: &paired,
		ObservedAt: at.Add(2 * time.Second), ReceivedAt: at.Add(3 * time.Second), ExpectedBasis: DemandBasis{"endpoint", "expected-" + id}, PairBasis: DemandBasis{"endpoint", "paired-" + id}, PathBasis: DemandBasis{"endpoint", "path-" + id}, FailureScope: "unknown"}
}

func TestStabilityNeedsMatchedRepliesAcrossIntervalsAndHasItsOwnClock(t *testing.T) {
	in := shadowTestInputs(t)
	for i, delta := range []time.Duration{0, 30 * time.Second, 60 * time.Second} {
		in.responses = append(in.responses, responseTestRecord(string(rune('a'+i)), "ws.chatgpt.com", capabilityClock.Add(delta)))
	}
	q := capabilityResult(t, nil, in, capabilityClock.Add(65*time.Second))
	if len(q.Rows) != 1 || q.Rows[0].NetPoints <= 0 || q.Rows[0].NetPoints > 10 {
		t.Fatal(q.Rows)
	}
	q = capabilityResult(t, nil, in, capabilityClock.Add(33*time.Minute))
	if q.Rows[0].NetPoints != 0 {
		t.Fatal("last receipt or newest reply refreshed oldest series proof", q.Rows[0])
	}
	in.responses = in.responses[:2]
	q = capabilityResult(t, nil, in, capabilityClock.Add(65*time.Second))
	if q.Rows[0].NetPoints != 0 {
		t.Fatal("two replies became sustained communication", q.Rows[0])
	}
	in.responses = append(in.responses, in.responses...)
	q = capabilityResult(t, nil, in, capabilityClock.Add(65*time.Second))
	if q.Rows[0].NetPoints != 0 {
		t.Fatal("duplicate receipts became independent replies")
	}
}

func TestResponseEfficiencyRequiresComparableNetworkBaselineAndTwoRequests(t *testing.T) {
	in := shadowTestInputs(t)
	a := responseTestRecord("a", "api.github.com", capabilityClock)
	a.Reference = &ResponseReference{Host: a.Host, Network: "tcp", RequestClass: a.RequestClass, Latency: "500ms", At: capabilityClock.Add(-time.Minute), Basis: DemandBasis{"endpoint_network", "healthy-reference"}}
	a.TimingBasis = DemandBasis{"endpoint_network", "processing-excluded"}
	b := a
	b.RequestID = "b"
	b.SentAt = b.SentAt.Add(time.Second)
	reply := b.SentAt.Add(100 * time.Millisecond)
	b.ReplyAt = &reply
	b.Deadline = b.Deadline.Add(time.Second)
	b.ObservedAt = b.ObservedAt.Add(time.Second)
	b.ReceivedAt = b.ReceivedAt.Add(time.Second)
	in.responses = []ResponseEvidence{a, b}
	q := capabilityResult(t, nil, in, b.ReceivedAt)
	want := 4 * math.Exp2(-b.ReceivedAt.Sub(a.SentAt).Seconds()/1200)
	if len(q.Rows) != 1 || math.Abs(q.Rows[0].NetPoints-want) > 1e-9 {
		t.Fatal(q.Rows, want)
	}
	in.responses[0].TimingBasis = DemandBasis{}
	q = capabilityResult(t, nil, in, b.ReceivedAt)
	if q.Rows[0].NetPoints != 0 {
		t.Fatal("server/application processing wait became network efficiency")
	}
	in.responses[0] = a
	ref := *a.Reference
	ref.Host = "other.test"
	in.responses[0].Reference = &ref
	q = capabilityResult(t, nil, in, b.ReceivedAt)
	if q.Rows[0].NetPoints != 0 {
		t.Fatal("different-host reference became comparable")
	}
}

func TestKnownExitFailureRemovesAllOldRolesAndDoesNotReviveAtExpiry(t *testing.T) {
	in := shadowTestInputs(t)
	a := highBandwidthEvent(t, "static.figma.com")
	r := responseTestRecord("failure", "ws.chatgpt.com", capabilityClock.Add(10*time.Second))
	r.Scope = DeliveryScope{Identity: capabilityScope().Identity, SourceIP: a.SourceIP, Service: "chatgpt.com", Network: "tcp", AddressFamily: "ipv4", Chains: a.Traffic.Chains}
	r.Scope.RuntimeID, r.Scope.ConfigurationID, r.Scope.CoreVersion = "runtime", "configuration", a.CoreVersion
	r.ReplyAt = nil
	r.FailureScope = "exit_confirmed"
	r.FailureBasis = DemandBasis{"endpoint", "confirmed-path-failure"}
	r.FaultID = "one-failure"
	in.responses = []ResponseEvidence{r, r}
	q := capabilityResult(t, []Event{a}, in, r.ReceivedAt)
	if len(q.Rows) != 1 || q.Rows[0].NetPoints != 0 || q.Rows[0].NegativePoints <= 0 || q.Rows[0].NegativePoints > 10 {
		t.Fatal(q.Rows)
	}
	q = capabilityResult(t, []Event{a}, in, capabilityClock.Add(6*time.Minute))
	for _, p := range q.Rows[0].Evidence {
		if p.Role == ScoreBandwidth && p.RawPoints > 0 && len(p.InvalidatedBy) == 0 {
			t.Fatal("fault expiry restored old delivery")
		}
	}
	// No attribution: an absent reply remains unknown, not an exit penalty.
	in.responses[0].FailureScope = "unknown"
	in.responses = in.responses[:1]
	q = capabilityResult(t, []Event{a}, in, r.ReceivedAt)
	if q.Rows[0].NetPoints <= 0 || q.Rows[0].NegativePoints != 0 {
		t.Fatal(q.Rows)
	}
}

func TestResponseEvidenceReadOnlyValidationAndHistoricalReceiptBoundary(t *testing.T) {
	dir := t.TempDir()
	r := responseTestRecord("one", "ws.chatgpt.com", capabilityClock)
	path := filepath.Join(dir, "response-evidence.json")
	raw, _ := json.Marshal(map[string]any{"schema_version": 1, "records": []ResponseEvidence{r}})
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	in, err := loadShadowInputs(dir)
	if err != nil {
		t.Fatal(err)
	}
	if in.responseHash == "" || len(in.responses) != 1 {
		t.Fatal(in)
	}
	rows, err := visibleResponses(in.responses, Filter{Until: r.ReceivedAt}, r.ReceivedAt)
	if err != nil || len(rows) != 0 {
		t.Fatal("exclusive receipt boundary", rows, err)
	}
	changed := r
	changed.RequestClass = "different"
	changed.ObservedAt = changed.ObservedAt.Add(time.Second)
	changed.ReceivedAt = changed.ReceivedAt.Add(time.Second)
	if _, err := visibleResponses([]ResponseEvidence{r, changed}, Filter{}, changed.ReceivedAt); err == nil {
		t.Fatal("rewritten request class accepted")
	}
	after, _ := os.ReadFile(path)
	if !reflect.DeepEqual(raw, after) {
		t.Fatal("evidence file changed")
	}
	if err := os.WriteFile(path, []byte(`{"schema_version":1,"records":[],"surprise":true}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadShadowInputs(dir); err == nil {
		t.Fatal("bad evidence silently ignored")
	}
}

func TestLateResponseDoesNotRenewTimeoutOrEraseExitAttribution(t *testing.T) {
	in := shadowTestInputs(t)
	r := responseTestRecord("late", "api.github.com", capabilityClock)
	r.ReplyAt = nil
	r.FailureScope = "exit_confirmed"
	r.FailureBasis = DemandBasis{"endpoint", "failure-oracle"}
	r.Reference = &ResponseReference{Host: r.Host, Network: "tcp", RequestClass: r.RequestClass, Latency: "100ms", At: capabilityClock.Add(-time.Minute), Basis: DemandBasis{"endpoint_network", "healthy-reference"}}
	r.TimingBasis = DemandBasis{"endpoint_network", "network-timing"}
	late := r
	reply := r.SentAt.Add(20 * time.Second)
	late.ReplyAt = &reply
	late.ObservedAt = reply
	late.ReceivedAt = reply.Add(time.Second)
	late.FailureScope = "unknown"
	late.FailureBasis = DemandBasis{}
	in.responses = []ResponseEvidence{r, late}
	q := capabilityResult(t, nil, in, late.ReceivedAt)
	if len(q.Rows) != 1 || q.Rows[0].NegativePoints <= 0 {
		t.Fatal("late update erased known failure", q.Rows)
	}
	for _, p := range q.Rows[0].Evidence {
		if p.RawPoints < 0 && !p.EvidenceAt.Equal(r.Deadline) {
			t.Fatal("late reply refreshed timeout age", p)
		}
	}
	q = capabilityResult(t, nil, in, r.Deadline.Add(33*time.Minute))
	if q.Rows[0].NegativePoints != 0 {
		t.Fatal("timeout deadline did not control expiry")
	}
}

func TestStabilityDoesNotExploitClockBucketBoundaries(t *testing.T) {
	in := shadowTestInputs(t)
	start := capabilityClock.Truncate(30 * time.Second).Add(30*time.Second - time.Millisecond)
	for i, delta := range []time.Duration{0, 2 * time.Millisecond, 30*time.Second + 2*time.Millisecond} {
		in.responses = append(in.responses, responseTestRecord(string(rune('a'+i)), "ws.chatgpt.com", start.Add(delta)))
	}
	q := capabilityResult(t, nil, in, start.Add(time.Minute))
	if q.Rows[0].NetPoints != 0 {
		t.Fatal("nearly simultaneous replies counted as separated intervals")
	}
}

func TestSeparateRoleClockCannotRenewBandwidth(t *testing.T) {
	in := shadowTestInputs(t)
	a := highBandwidthEvent(t, "static.figma.com")
	for i, delta := range []time.Duration{180 * time.Second, 210 * time.Second, 240 * time.Second} {
		in.responses = append(in.responses, responseTestRecord(string(rune('a'+i)), "ws.chatgpt.com", capabilityClock.Add(delta)))
	}
	q := capabilityResult(t, []Event{a}, in, capabilityClock.Add(33*time.Minute))
	if len(q.Rows) != 1 || q.Rows[0].NetPoints <= 0 || q.Rows[0].NetPoints > 10 {
		t.Fatal(q.Rows)
	}
	for _, role := range q.Rows[0].Roles {
		if role.Role == ScoreBandwidth && role.PositivePoints != 0 {
			t.Fatal("stability clock renewed bandwidth", role)
		}
	}
}
