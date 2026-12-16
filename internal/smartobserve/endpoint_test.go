package smartobserve

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"localclash/internal/mihomoapi"
	"localclash/internal/smartexternal"
)

func endpointTraffic(t *testing.T, at time.Time, seq uint64, id, node, group, runtime, config string, down int64) Event {
	t.Helper()
	e := shadowTestPart(t, seq, 0, 1, "release-assets.githubusercontent.com", "192.0.2.10", "tcp", []string{node, group}, shadowWindowAt(at, seq, down, seq))
	e.Traffic.EndpointID = id
	e.Traffic.RuntimeID = runtime
	e.Traffic.ConfigurationID = config
	e.ID = digest([]any{e.CoreVersion, runtime, seq, 0})
	return e
}

func endpointController() smartexternal.Status {
	return smartexternal.Status{SchemaVersion: 1, Model: smartexternal.RelativeModel, Mode: "apply", Applied: true,
		Identity: smartexternal.Identity{RuntimeID: "new", ConfigurationID: "current", CoreVersion: "new-version"}, SupportedModels: []string{smartexternal.RelativeModel}, SupportsRequestPolicy: true, SupportsEvidenceScope: true, SupportsProofID: true, SupportsEndpointID: true}
}

func TestEndpointPublishUsesCurrentEnvelopeWithUnchangedEvidence(t *testing.T) {
	dir := t.TempDir()
	at := time.Date(2026, 12, 16, 8, 0, 0, 0, time.UTC)
	id := strings.Repeat("a", 64)
	e := endpointTraffic(t, at, 1, id, "exit", "old-pool", "old", "old-config", 8_000_000)
	e2 := endpointTraffic(t, at.Add(time.Second), 1, id, "renamed", "new-pool", "new", "current", 2_000_000)
	legacy := endpointTraffic(t, at, 2, "", "exit", "new-pool", "new", "current", 80_000_000)
	legacy.CoreVersion = "new-version"
	putStoredEvents(t, dir, e, e2, legacy)
	controller := endpointController()
	state := make(chan smartexternal.Snapshot, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			var payload smartexternal.Snapshot
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Error(err)
			}
			controller.Revision = payload.Revision
			if payload.RequestPolicy != nil {
				controller.RequestPolicyVersion = payload.RequestPolicy.Version
			}
			state <- payload
		}
		json.NewEncoder(w).Encode(controller)
	}))
	defer server.Close()
	client, err := mihomoapi.New(server.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	pub := RewardPublisher{Mode: "apply"}
	status := pub.Publish(context.Background(), client, dir, at.Add(2*time.Second))
	if status.State != "published" || !status.Applied || len(status.Decisions) != 1 {
		t.Fatalf("missing ACK or duplicate scope: %+v", status)
	}
	payload := <-state
	if !payload.EndpointMode || payload.Identity != controller.Identity || len(payload.Entries) != 1 {
		t.Fatalf("bad envelope: %+v", payload)
	}
	entry := payload.Entries[0]
	if entry.EndpointID != id || entry.Points <= 0 || entry.ProofID == "" || !entry.EvidenceAt.Equal(at) || !entry.ExpiresAt.Equal(at.Add(smartexternal.Lifetime)) || entry.ConfirmationFlow != 0 {
		t.Fatalf("legacy, stale, or double-counted proof: %+v", entry)
	}
	d := status.Decisions[0]
	if d.EndpointID != id || d.EvidenceOrigin == nil || d.EvidenceOrigin.RuntimeID != "old" || d.Identity != controller.Identity || d.EntryID != entry.ID {
		t.Fatalf("lost audit boundaries: %+v", d)
	}
	c := endpointController()
	c.ConfigurationID = "again"
	c.RuntimeID = "after-restart"
	result, err := new(AdviceEngine).UpdateForController(dir, at.Add(3*time.Second), c)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.BandwidthRows) != 1 || result.BandwidthRows[0].ProofID != entry.ProofID || result.BandwidthRows[0].ID != entry.ID || result.BandwidthRows[0].Points >= entry.Points {
		t.Fatal("poll or restart renewed an award")
	}
	c.SupportsEndpointID = false
	c.RuntimeID, c.ConfigurationID = "new", "current"
	result, err = new(AdviceEngine).UpdateForController(dir, at.Add(3*time.Second), c)
	if err != nil {
		t.Fatal(err)
	}
	legacyPayload := result.applySnapshot(c.Identity, 0, result.BandwidthRows)
	raw, _ := json.Marshal(legacyPayload)
	if len(legacyPayload.Entries) != 1 || strings.Contains(string(raw), "endpoint_") {
		t.Fatalf("unsupported extension sent to legacy controller %s", raw)
	}
}

func TestEndpointRevocationAndExpirySurviveRenameAndRestart(t *testing.T) {
	dir := t.TempDir()
	at := time.Date(2026, 12, 16, 8, 0, 0, 0, time.UTC)
	a, b := strings.Repeat("a", 64), strings.Repeat("b", 64)
	e := endpointTraffic(t, at, 1, a, "old", "old-pool", "old", "v1", 5_000_000)
	replacement := endpointTraffic(t, at, 2, b, "old", "old-pool", "old", "v1", 5_000_000)
	putStoredEvents(t, dir, e, replacement)
	c := endpointController()
	c.Revocations = []smartexternal.Revocation{{EndpointID: a, Group: "new-pool", Node: "renamed", SourceIP: e.SourceIP, Destination: e.Destination, Network: e.Network, AddressFamily: e.AddressFamily, At: at.Add(time.Second), Until: at.Add(time.Minute)}}
	for _, age := range []time.Duration{2 * time.Second, 2 * time.Minute, smartexternal.Lifetime} {
		r, err := new(AdviceEngine).UpdateForController(dir, at.Add(age), c)
		if err != nil {
			t.Fatal(err)
		}
		rewarded := map[string]bool{}
		for _, row := range r.BandwidthRows {
			if row.Points > 0 {
				rewarded[row.EndpointID] = true
			}
		}
		if rewarded[a] || rewarded[b] != (age < smartexternal.Lifetime) {
			t.Fatalf("age %v invalid holds: %v", age, rewarded)
		}
	}
}

func TestEndpointWindowsSpanMembershipButNotProducerRestart(t *testing.T) {
	at := time.Date(2026, 12, 16, 8, 0, 0, 0, time.UTC)
	id := strings.Repeat("a", 64)
	resolver, err := loadServiceResolver(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		runtime, id string
		want        bool
	}{{"process", id, true}, {"restart", id, false}, {"process", strings.Repeat("b", 64), false}} {
		a := endpointTraffic(t, at, 1, id, "old", "first", "process", "v1", 3_000_000)
		b := endpointTraffic(t, at.Add(time.Second), 2, tc.id, "renamed", "second", tc.runtime, "v2", 3_000_000)
		a.Destination, b.Destination = "asset.unclassified.test", "asset.unclassified.test"
		result := buildBandwidthCandidates(candidateTestBatches(a, b), resolver, defaultHostRoles(), at.Add(2*time.Second), nil)
		if (len(result) == 1) != tc.want {
			t.Fatalf("cross-segment attribution: %+v result=%+v", tc, result)
		}
	}
}
func TestEndpointTrafficMalformedID(t *testing.T) {
	at := time.Now()
	for _, id := range []string{"not-an-id", strings.Repeat("A", 64), strings.Repeat("f", 64), ""} {
		e := endpointTraffic(t, at, 1, id, "x", "y", "r", "v", 2_000_000)
		raw, _ := json.Marshal(e)
		got, err := parseTraffic(string(raw), at.Add(time.Second), "test")
		if ok := id == "" || smartexternal.ValidEndpointID(id); (err == nil) != ok || ok && got.Traffic.EndpointID != id {
			t.Fatalf("ID acceptance %q: %v", id, err)
		}
	}
}

func TestEndpointSameTickAliasesCountRealBytesOnly(t *testing.T) {
	at := time.Date(2026, 12, 16, 8, 0, 0, 0, time.UTC)
	id := strings.Repeat("a", 64)
	resolver, err := loadServiceResolver(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	part := func(i, flow uint64, group string, bytes int64) Event {
		e := shadowTestPart(t, 1, i, 3, "release-assets.githubusercontent.com", "192.0.2.1", "tcp", []string{"alias", group}, shadowWindowAt(at, 1, bytes, flow))
		e.Traffic.EndpointID = id
		return e
	}
	a, b, c := part(0, 1, "automatic", 3_000_000), part(1, 3, "full", 4_000_000), part(2, 2, "service", 2_000_000)
	var proof string
	for _, order := range [][]Event{{a, b, c}, {c, b, a}, {b, c, a}} {
		r := buildBandwidthCandidates(candidateTestBatches(order...), resolver, defaultHostRoles(), at.Add(time.Second), nil)
		if len(r) != 1 || r[0].Evidence.DownloadBytes != 9_000_000 || len(r[0].Evidence.EventIDs) != 3 {
			t.Fatalf("lost real traffic across pools: %+v", r)
		}
		if proof != "" && proof != r[0].Evidence.ID {
			t.Fatal("unstable proof ordering")
		}
		proof = r[0].Evidence.ID
	}
	for _, bad := range []Event{part(2, 1, "alias", 3_000_000), part(2, 2, "automatic", 2_000_000)} {
		if r := buildBandwidthCandidates(candidateTestBatches(a, b, bad), resolver, defaultHostRoles(), at.Add(time.Second), nil); len(r) != 0 {
			t.Fatal("duplicate or overlapping flow credited")
		}
	}
}

func TestEndpointCoverageAcrossRuntimeBoundary(t *testing.T) {
	at := time.Date(2026, 12, 16, 8, 0, 0, 0, time.UTC)
	e := endpointTraffic(t, at, 1, strings.Repeat("a", 64), "origin", "auto", "old", "old-config", 5_000_000)
	resolver, err := loadServiceResolver(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	c := endpointController()
	snapshot := ReplaySnapshot{Complete: true, DecisionManifest: DecisionManifest{Identity: c.Identity, EndpointMode: true, Mode: "apply", SnapshotAppliedAtAck: &c.Applied, At: at.Add(time.Second)}}
	for _, mode := range []bool{true, false} {
		snapshot.EndpointMode = mode
		r, err := compareBandwidthCoverage([]ReplaySnapshot{snapshot}, []Event{e}, nil, nil, resolver, ReplayOptions{Since: at, Until: at.Add(time.Minute)})
		if err != nil || r == nil || r.Clocks != 1 || (r.Known == 1) != mode {
			t.Fatalf("replay used wrong endpoint contract: mode=%v %+v %v", mode, r, err)
		}
	}
}

func TestEndpointShadowWithdrawalsFollowExit(t *testing.T) {
	in := shadowTestInputs(t)
	at := capabilityClock
	key := strings.Repeat("a", 64)
	a := endpointTraffic(t, at, 1, key, "first", "primary", "before", "old", 15_000_000)
	b := endpointTraffic(t, at.Add(time.Second), 2, key, "other", "full", "before", "changed", 14_000_000)
	c := endpointTraffic(t, at.Add(time.Second), 3, strings.Repeat("b", 64), "first", "primary", "before", "changed", 12_000_000)
	traffic := []Event{a, b, c}
	rev := Event{ID: "reason", Event: "external_reward_revoked", At: at.Add(2 * time.Second), ReceivedAt: at.Add(2 * time.Second), RuntimeID: "after", ConfigurationID: "new", CoreVersion: "new-core", Revocation: &smartexternal.Revocation{EndpointID: key, SourceIP: a.SourceIP, Network: a.Network, AddressFamily: a.AddressFamily, Destination: a.Destination, Node: "replacement", Group: "another", At: at.Add(2 * time.Second), Until: at.Add(time.Minute)}}
	var changes shadowHistory
	before, err := buildShadowQuality(traffic, nil, nil, in, Filter{}, at.Add(1500*time.Millisecond))
	if err != nil || len(before.Delivery) != 2 || len(before.CapabilityScoring.Rows) != 2 {
		t.Fatalf("alias split or same name conflated: %v, %d delivery rows", err, len(before.Delivery))
	}
	changes.update(before)
	after, err := buildShadowQuality(traffic, nil, []Event{rev}, in, Filter{}, at.Add(3*time.Second))
	if err != nil || len(after.Delivery) != 2 {
		t.Fatal(err)
	}
	for _, row := range after.Delivery {
		if row.EndpointID == "" || (row.Curves[0].FreshBest == nil) != (row.EndpointID == key) {
			t.Fatal("withdrawal was lost or transferred to another exit")
		}
	}
	found := false
	for _, change := range changes.update(after) {
		for _, r := range change.Reasons {
			if r == "delivery_evidence_withdrawn" && len(change.WithdrawalIDs) == 1 {
				found = true
			}
		}
	}
	if !found {
		t.Fatal("missing withdrawal provenance after restart")
	}
	window := Filter{Since: at.Add(-time.Second), Until: at.Add(time.Minute)}
	history := newBandwidthReplay(traffic, nil, []Event{rev}, nil, window, true)
	history.addFrame(before, in, window)
	history.addFrame(after, in, window)
	for i, f := range history.report.Frames {
		if len(f.Rows) != 2 {
			t.Fatalf("expected two distinct endpoints, got %d", len(f.Rows))
		}
		for _, row := range f.Rows {
			for _, m := range bandwidthHistoryModels {
				got := row.Scores[m.name]
				if (got != nil && got.Points > 0) != (i == 0 || row.EndpointID != key) {
					t.Fatalf("wrong %s history after endpoint withdrawal at frame %d", m.name, i)
				}
			}
		}
	}
}

func TestEndpointReceiptAliasNeedsImmutableProof(t *testing.T) {
	id := capabilityScope().Identity
	old := smartexternal.Identity{RuntimeID: "earlier", ConfigurationID: "older", CoreVersion: "previous"}
	at := capabilityClock
	d := &RewardDecision{DecisionRecord: DecisionRecord{EndpointID: strings.Repeat("a", 64), EvidenceOrigin: &old, Identity: id, At: at, Network: "tcp", EntryID: "exit", Chains: []string{"old alias", "old pool"}, Bandwidth: &BandwidthAudit{ProofID: "verified"}}}
	index := proofIndex{decisionKey(id, 1, "exit"): d}
	p := &smartexternal.PreferredEvidence{EntryID: "exit"}
	x := selectionTestReceiptAt(at.Add(time.Second), "example.test", &smartexternal.SelectionComparison{PreferredEvidence: p})
	e := x.Event
	e.ExternalReward = &x.ExternalRewardObservation
	if _, ok := index.match(e); ok {
		t.Fatal("accepted rename without immutable proof")
	}
	p.Reuse = &smartexternal.ProofReuse{ProofID: "wrong"}
	if _, ok := index.match(e); ok {
		t.Fatal("accepted a different proof")
	}
	p.Reuse.ProofID = "verified"
	if k, ok := index.match(e); !ok || k.id != old || k.proof != "verified" {
		t.Fatal("lost original delivery across rename")
	}
	d.EndpointID = ""
	if _, ok := index.match(e); ok {
		t.Fatal("legacy receipt bypassed exact name check")
	}
}
