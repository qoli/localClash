package smartobserve

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"localclash/internal/smartexternal"
)

func shadowTestInputs(t *testing.T) shadowInputs {
	t.Helper()
	in, err := loadShadowInputs(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return in
}

func shadowTestPart(t *testing.T, batch, index, count uint64, host, source, network string, chain []string, windows ...TrafficWindow) Event {
	t.Helper()
	e := Event{SchemaVersion: 1, Event: "traffic_sample", CoreVersion: "test-core", SourceIP: source, Destination: host, Network: network, AddressFamily: "ipv4", Traffic: &TrafficSample{RuntimeID: "runtime", ConfigurationID: "configuration", BatchSequence: batch, PartIndex: index, PartCount: count, Chains: chain, Windows: windows}}
	e.At = windows[len(windows)-1].At
	e.ReceivedAt = e.At.Add(time.Millisecond)
	e.ID = digest([]any{e.CoreVersion, e.Traffic.RuntimeID, batch, index})
	return e
}

func shadowWindowAt(at time.Time, seq uint64, bytes int64, producer uint64) TrafficWindow {
	return TrafficWindow{Start: at.Add(-time.Second), At: at, Duration: "1s", Sequence: seq, Download: bytes, Connections: 1, FirstFlow: producer, LastFlow: producer}
}

func shadowRow(t *testing.T, q ShadowQuality, host string) ShadowDelivery {
	t.Helper()
	for _, r := range q.Delivery {
		for _, h := range r.Hosts {
			if h.Host == host {
				return r
			}
		}
	}
	t.Fatalf("missing shadow row %s", host)
	return ShadowDelivery{}
}

func TestShadowHostHintsAreVersionedAndNeverBulkDemand(t *testing.T) {
	in := shadowTestInputs(t)
	for _, tc := range []struct{ host, role string }{{"release-assets.githubusercontent.com", "artifact_download"}, {"a.googlevideo.com", "media_segment"}, {"evilgooglevideo.com", "unknown"}, {"static.figma.com", "startup_asset"}, {"www.figma.com", "unknown"}} {
		if got := in.roles.match(tc.host); got.Role != tc.role {
			t.Fatalf("%s: %+v", tc.host, got)
		}
	}
	dir := t.TempDir()
	policy := HostRolePolicy{SchemaVersion: 1, Version: "operator-v1", Rules: []HostRoleRule{{ID: "suffix", Host: "example.test", Match: "suffix", Role: "mixed", Reason: "shared host"}, {ID: "exact", Host: "assets.example.test", Match: "exact", Role: "startup_asset", Reason: "candidate only"}}}
	raw, _ := json.Marshal(policy)
	if err := os.WriteFile(filepath.Join(dir, "host-roles.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	custom, err := loadShadowInputs(dir)
	if err != nil {
		t.Fatal(err)
	}
	if custom.roleHash == in.roleHash || custom.roles.match("assets.example.test").RuleID != "exact" || custom.roles.match("release-assets.githubusercontent.com").Role != "unknown" {
		t.Fatal("configured roles silently merged defaults or lost provenance")
	}
	if err := os.WriteFile(filepath.Join(dir, "host-roles.json"), []byte(`{"schema_version":1,"version":"bad","rulse":[]}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadShadowInputs(dir); err == nil {
		t.Fatal("invalid configured role file silently fell back")
	}
}

func TestShadowDeliveryAggregatesAlignedBytesAndKeepsScopesSeparate(t *testing.T) {
	in := shadowTestInputs(t)
	at := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
	chain := []string{"exit", "smart", "YouTube"}
	a := shadowTestPart(t, 1, 0, 4, "a.googlevideo.com", "192.0.2.1", "tcp", chain, shadowWindowAt(at, 1, 8_000_000, 1), shadowWindowAt(at.Add(time.Second), 2, 10_000_000, 1))
	b := shadowTestPart(t, 1, 1, 4, "b.googlevideo.com", "192.0.2.1", "tcp", chain, shadowWindowAt(at, 1, 12_000_000, 2), shadowWindowAt(at.Add(time.Second), 2, 0, 0))
	c := shadowTestPart(t, 1, 2, 4, "c.googlevideo.com", "192.0.2.2", "tcp", chain, shadowWindowAt(at, 1, 90_000_000, 3))
	d := shadowTestPart(t, 1, 3, 4, "d.googlevideo.com", "192.0.2.1", "udp", chain, shadowWindowAt(at, 1, 80_000_000, 4))
	b.ReceivedAt = a.ReceivedAt.Add(2 * time.Second)
	q, err := buildShadowQuality([]Event{a, b, c, d}, nil, nil, in, Filter{}, b.ReceivedAt)
	if err != nil {
		t.Fatal(err)
	}
	if q.Mode != "shadow_only" || q.PublishesToSmart || len(q.Delivery) != 3 {
		t.Fatal(q)
	}
	r := shadowRow(t, q, "a.googlevideo.com")
	proof := r.Curves[0].HistoricalBest
	if proof.DownloadBytes != 20_000_000 || proof.BytesPerSecond != 20_000_000 || proof.Duration != "1s" || !proof.ReceivedAt.Equal(b.ReceivedAt) || len(proof.EventIDs) != 2 {
		t.Fatalf("misaligned or prematurely available proof: %+v", proof)
	}
	if r.Curves[1].HistoricalBest != nil || r.Curves[2].HistoricalBest != nil {
		t.Fatal("missing long windows became zero-padded evidence")
	}
	q, err = buildShadowQuality([]Event{a, b, c, d}, nil, nil, in, Filter{}, a.ReceivedAt)
	if err != nil || len(q.Delivery) != 0 || len(q.TrafficGaps) != 1 {
		t.Fatal("incomplete batch earned evidence", q, err)
	}
}

func TestShadowMissingProducerAndOverlappingWindowsNeverProveIndependentTasks(t *testing.T) {
	in := shadowTestInputs(t)
	at := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
	chain := []string{"exit", "smart"}
	a := shadowTestPart(t, 1, 0, 2, "a.googlevideo.com", "192.0.2.1", "tcp", chain, shadowWindowAt(at, 1, 10, 1), shadowWindowAt(at.Add(time.Second), 2, 10, 2))
	b := shadowTestPart(t, 1, 1, 2, "b.googlevideo.com", "192.0.2.1", "tcp", chain, shadowWindowAt(at, 1, 10, 0), shadowWindowAt(at.Add(time.Second), 2, 0, 0))
	q, err := buildShadowQuality([]Event{a, b}, nil, nil, in, Filter{}, b.ReceivedAt)
	if err != nil {
		t.Fatal(err)
	}
	c := q.Delivery[0].Curves[0]
	if c.HistoricalBest.FirstProducer != 0 || c.SecondDisjointProducer != nil {
		t.Fatal("unknown producer was replaced by a known parallel producer", c)
	}
	b.Traffic.Windows[0].FirstFlow, b.Traffic.Windows[0].LastFlow = 3, 2
	q, err = buildShadowQuality([]Event{a, b}, nil, nil, in, Filter{}, b.ReceivedAt)
	if err != nil || q.Delivery[0].Curves[0].HistoricalBest.FirstProducer != 0 {
		t.Fatal(q, err)
	}
}

func TestShadowSmallTransferSplitsRetainBytesWithoutCreatingBulkEvidence(t *testing.T) {
	in := shadowTestInputs(t)
	at := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
	e := shadowTestPart(t, 1, 0, 1, "a1-us.huowei.net", "192.0.2.1", "tcp", []string{"exit", "smart"}, shadowWindowAt(at, 1, 4215, 1), shadowWindowAt(at.Add(time.Second), 2, 3010, 1))
	q, err := buildShadowQuality([]Event{e}, nil, nil, in, Filter{}, e.ReceivedAt)
	if err != nil {
		t.Fatal(err)
	}
	c := q.Delivery[0].Curves[0]
	if c.HistoricalBest.DownloadBytes != 4215 || c.HistoricalBest.BytesPerSecond != 4215 || c.SecondDisjointProducer != nil || q.Delivery[0].Curves[1].HistoricalBest != nil {
		t.Fatal(q)
	}
	if len(q.Tasks) != 0 || len(q.Penalties) != 0 {
		t.Fatal("small unknown transfer became an inferred demand or failure")
	}
}

func TestShadowDeliveryFreshnessDoesNotRefreshFromLaterSmallTraffic(t *testing.T) {
	in := shadowTestInputs(t)
	at := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
	a := shadowTestPart(t, 1, 0, 1, "unknown.example", "192.0.2.1", "tcp", []string{"exit", "smart"}, shadowWindowAt(at, 1, 20_000_000, 1))
	b := shadowTestPart(t, 2, 0, 1, "unknown.example", "192.0.2.1", "tcp", []string{"exit", "smart"}, shadowWindowAt(at.Add(2*time.Minute), 121, 7225, 2))
	q, err := buildShadowQuality([]Event{a, b}, nil, nil, in, Filter{Since: at.Add(time.Minute)}, at.Add(2*time.Minute+time.Second))
	if err != nil {
		t.Fatal(err)
	}
	p := q.Delivery[0].Curves[0].FreshBest
	if p == nil || !p.At.Equal(at) || !p.ExpiresAt.Equal(at.Add(33*time.Minute)) || !p.LookbackOnly || math.Abs(p.FreshMBPerSecond-20*math.Exp2(-121.0/1200)) > 1e-12 {
		t.Fatal(p)
	}
	if q.Delivery[0].Role != "unknown" {
		t.Fatal("unknown host lost actual delivery evidence")
	}
	gap := Event{At: at.Add(-time.Millisecond), ReceivedAt: at.Add(-time.Millisecond), Event: "gap"}
	q, err = buildShadowQuality([]Event{a}, []Event{gap}, nil, in, Filter{}, at.Add(time.Second))
	if err != nil || q.Delivery[0].Curves[0].HistoricalBest != nil {
		t.Fatal("proof crossed explicit gap", q, err)
	}
}

func TestShadowWithdrawalsInvalidateOnlyMatchingProofAndLateRevalidationDoesNotRestoreOldProof(t *testing.T) {
	in := shadowTestInputs(t)
	at := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
	chain := []string{"exit", "smart"}
	a := shadowTestPart(t, 1, 0, 1, "assets.example", "192.0.2.1", "tcp", chain, shadowWindowAt(at, 1, 20_000_000, 1))
	rev := Event{ID: "revoked", Event: "external_reward_revoked", At: at.Add(time.Second), ReceivedAt: at.Add(time.Second), RuntimeID: "runtime", ConfigurationID: "configuration", CoreVersion: "test-core", Revocation: &smartexternal.Revocation{SourceIP: a.SourceIP, Network: "tcp", AddressFamily: "ipv4", Destination: a.Destination, Node: "exit", Group: "smart", At: at.Add(time.Second), Until: at.Add(time.Minute)}}
	before, err := buildShadowQuality([]Event{a}, nil, nil, in, Filter{}, at.Add(500*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	history := new(shadowHistory)
	history.update(before)
	q, err := buildShadowQuality([]Event{a}, nil, []Event{rev}, in, Filter{}, at.Add(2*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	c := q.Delivery[0].Curves[0]
	if c.FreshBest != nil || c.HistoricalBest == nil || c.HistoricalBest.FreshEligible || len(c.HistoricalBest.WithdrawalIDs) != 1 {
		t.Fatal(c)
	}
	found := false
	for _, change := range history.update(q) {
		for _, reason := range change.Reasons {
			found = found || reason == "delivery_evidence_withdrawn" && len(change.WithdrawalIDs) == 1
		}
	}
	if !found {
		t.Fatal("withdrawal lost its change reason")
	}
	b := shadowTestPart(t, 2, 0, 1, a.Destination, a.SourceIP, "tcp", chain, shadowWindowAt(at.Add(5*time.Second), 6, 10_000_000, 2))
	revalidated := rev
	revalidated.ID = "revalidated"
	revalidated.At = at.Add(6 * time.Second)
	revalidated.ReceivedAt = revalidated.At
	r2 := *rev.Revocation
	r2.Until = r2.At
	revalidated.Revocation = &r2
	q, err = buildShadowQuality([]Event{a, b}, nil, []Event{rev, revalidated}, in, Filter{}, at.Add(7*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	c = q.Delivery[0].Curves[0]
	if c.FreshBest == nil || !c.FreshBest.At.Equal(b.At) || c.HistoricalBest.FreshEligible {
		t.Fatal("old proof revived or new proof remained blocked", c)
	}
}

func TestShadowIdleTailAndTinyLaterBytesDoNotRefreshOriginalBulkProof(t *testing.T) {
	in := shadowTestInputs(t)
	at := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
	windows := []TrafficWindow{shadowWindowAt(at, 1, 20_000_000, 1)}
	for i := 2; i <= 10; i++ {
		bytes := int64(0)
		producer := uint64(0)
		if i == 10 {
			bytes, producer = 1, 2
		}
		windows = append(windows, shadowWindowAt(at.Add(time.Duration(i-1)*time.Second), uint64(i), bytes, producer))
	}
	e := shadowTestPart(t, 1, 0, 1, "static.figma.com", "192.0.2.1", "tcp", []string{"exit", "smart"}, windows...)
	q, err := buildShadowQuality([]Event{e}, nil, nil, in, Filter{}, at.Add(20*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range q.Delivery[0].Curves {
		if c.HistoricalBest == nil || !c.HistoricalBest.EvidenceAt.Equal(at) || !c.HistoricalBest.ExpiresAt.Equal(at.Add(33*time.Minute)) {
			t.Fatal("idle tail rejuvenated delivery", c)
		}
		if math.Abs(c.HistoricalBest.Freshness.Factor-0.5) > 1e-12 {
			t.Fatal(c)
		}
	}
}

func TestShadowDuplicateTrafficIsIdempotentAndConflictsAreExplicit(t *testing.T) {
	at := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
	a := shadowTestPart(t, 1, 0, 1, "assets.example", "192.0.2.1", "tcp", []string{"exit", "smart"}, shadowWindowAt(at, 1, 10, 1))
	b := a
	b.ReceivedAt = b.ReceivedAt.Add(time.Second)
	b.Source = "another segment"
	rows, err := uniqueShadowTraffic([]Event{b, a})
	if err != nil || len(rows) != 1 || !rows[0].ReceivedAt.Equal(a.ReceivedAt) {
		t.Fatal(rows, err)
	}
	b.Traffic = &TrafficSample{RuntimeID: "runtime", ConfigurationID: "configuration", BatchSequence: 1, PartCount: 1, Chains: a.Traffic.Chains, Windows: []TrafficWindow{shadowWindowAt(at, 1, 11, 1)}}
	if _, err = uniqueShadowTraffic([]Event{a, b}); err == nil {
		t.Fatal("conflicting duplicate silently replaced evidence")
	}
}

func TestShadowQueryCannotAlterRelativeSnapshotOrAppliedPreference(t *testing.T) {
	dir := t.TempDir()
	at := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
	e := shadowTestPart(t, 1, 0, 1, "static.figma.com", "192.0.2.1", "tcp", []string{"exit", "smart"}, shadowWindowAt(at, 1, 20_000_000, 1))
	if err := withStore(dir, true, func(s *store) error { _, err := s.append([]Event{e}, nil); return err }); err != nil {
		t.Fatal(err)
	}
	engine := new(AdviceEngine)
	before, err := engine.Update(dir, at.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	policyPath := filepath.Join(dir, "smart-external-rewards-applied.json")
	if err := os.WriteFile(policyPath, []byte("true\n"), 0600); err != nil {
		t.Fatal(err)
	}
	q, err := Query(dir, Filter{}, at.Add(time.Second))
	if err != nil || len(q.ShadowQuality.Delivery) != 1 {
		t.Fatal(q, err)
	}
	after, err := engine.Update(dir, at.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	identity := smartexternal.Identity{RuntimeID: e.Traffic.RuntimeID, ConfigurationID: e.Traffic.ConfigurationID, CoreVersion: e.CoreVersion}
	a, _ := json.Marshal(before.RelativeSnapshot(identity, 0))
	b, _ := json.Marshal(after.RelativeSnapshot(identity, 0))
	if !reflect.DeepEqual(a, b) {
		t.Fatal("query changed controller payload")
	}
	raw, _ := os.ReadFile(policyPath)
	if strings.TrimSpace(string(raw)) != "true" {
		t.Fatal("query changed applied preference")
	}
}
