package smartobserve

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"localclash/internal/smartexternal"
)

func unknownDelivery(t *testing.T, host string, n int) Event {
	t.Helper()
	var ws []TrafficWindow
	for i := 1; i <= n; i++ {
		ws = append(ws, shadowWindowAt(capabilityClock.Add(time.Duration(i)*time.Second), uint64(i), 20_000_000, 7))
	}
	return shadowTestPart(t, 1, 0, 1, host, candidateTestSource, "tcp", []string{"exit", "smart"}, ws...)
}

func TestUnclassifiedBandwidthEvidence(t *testing.T) {
	for _, tc := range []struct {
		host       string
		n          int
		confidence float64
	}{
		{"unlisted.example", 1, 0}, {"unlisted.example", 4, 0}, {"unlisted.example", 5, .225}, {"unlisted.example", 10, .325},
		{"api.telegram.org", 10, 0}, {"web.telegram.org", 10, 0}, {"ws.chatgpt.com", 10, 0}, {"api.github.com", 10, 0},
		{"192.0.2.1", 10, 0}, {"local", 10, 0}, {"static.figma.com", 1, .20}, {"static.figma.com", 5, .45},
	} {
		e := unknownDelivery(t, tc.host, tc.n)
		got := buildBandwidthCandidates(candidateTestBatches(e), serviceResolver{}, defaultHostRoles(), e.ReceivedAt, nil)
		if tc.confidence == 0 {
			if len(got) != 0 {
				t.Fatalf("unexpected proof %s ticks=%d", tc.host, tc.n)
			}
			continue
		}
		if len(got) != 1 || got[0].Confidence != tc.confidence || !got[0].EvidenceAt.Equal(e.Traffic.Windows[0].At) {
			t.Fatalf("bad evidence %s ticks=%d: %+v", tc.host, tc.n, got)
		}
		requireCandidatePoints(t, got[0].RawPoints, .6*tc.confidence)
		if (tc.host == "unlisted.example") != (got[0].Qualification == unclassifiedSustained) {
			t.Fatal("incorrect proof classification")
		}
	}
}

func TestUnclassifiedDistinctFlowsAndBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*Event)
		ok   bool
	}{
		{"independent", func(e *Event) {}, true},
		{"same producer", func(e *Event) { e.Traffic.Windows[1].FirstFlow = 7 }, false},
		{"unattributed", func(e *Event) { e.Traffic.Windows[0].FirstFlow = 0 }, false},
		{"expired pair", func(e *Event) { e.Traffic.Windows[1] = shadowWindowAt(e.At.Add(10*time.Second), 2, 20_000_000, 8) }, false},
		{"overlap", func(e *Event) { e.Traffic.Windows[1] = shadowWindowAt(e.At.Add(-time.Millisecond), 2, 20_000_000, 8) }, false},
		{"slow repeat", func(e *Event) { e.Traffic.Windows[0].Download = 1_000_000 }, false},
		{"direct", func(e *Event) { e.Traffic.Chains[0] = "DIRECT" }, false},
		{"incomplete", func(e *Event) { e.Traffic.PartCount = 2 }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := unknownDelivery(t, "bulk.example", 2)
			e.Traffic.Windows[1].FirstFlow = 8
			e.Traffic.Windows[1].LastFlow = 8
			tc.edit(&e)
			now := e.ReceivedAt.Add(time.Minute)
			batches := candidateTestBatches(e)
			got := buildBandwidthCandidates(batches, serviceResolver{}, defaultHostRoles(), now, nil)
			if !tc.ok {
				if len(got) != 0 {
					t.Fatal("unqualified pair")
				}
				return
			}
			if len(got) != 1 || got[0].Qualification != unclassifiedRepeated || got[0].SustainedRate != nil || got[0].Confidence != .1 {
				t.Fatal(got)
			}
			rev := smartexternal.Revocation{SourceIP: e.SourceIP, Destination: e.Destination, AddressFamily: e.AddressFamily, Network: e.Network, Group: "smart", Node: "exit", At: e.Traffic.Windows[0].At}
			revoked := map[smartexternal.Identity][]smartexternal.Revocation{got[0].Identity: {rev}}
			if len(buildBandwidthCandidates(batches, serviceResolver{}, defaultHostRoles(), now, revoked)) != 0 {
				t.Fatal("revoked first delivery resurrected")
			}
		})
	}
}

func TestUnclassifiedCoverageReplay(t *testing.T) {
	archive := t.TempDir()
	e := unknownDelivery(t, "bulk.example", 5)
	writeShadowArchive(t, archive, e)
	id := smartexternal.Identity{CoreVersion: e.CoreVersion, RuntimeID: e.Traffic.RuntimeID, ConfigurationID: e.Traffic.ConfigurationID}
	for i := 0; i < 5; i++ {
		now := e.At.Add(time.Duration(i) * time.Second)
		a := AdviceResult{AsOf: now, ScoringModel: bandwidthModel}
		s := a.applySnapshot(id, uint64(i), nil)
		if i == 3 {
			s.ConfigurationID = "other"
		}
		applied := i != 4
		m := makeDecisionManifest(a, s, nil, &applied, "controller_acknowledged_snapshot")
		data, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		writeArchive(t, archive, "mihomo-shadow.jsonl", map[string]any{"received_at": now, "kind": "log", "message": DecisionManifestPrefix + string(data)})
	}
	opts := ReplayOptions{Since: capabilityClock, Until: capabilityClock.Add(time.Minute), CompareCoverage: true}
	r, err := ReplayRewards(archive, t.TempDir(), opts)
	if err != nil {
		t.Fatal(err)
	}
	c := r.BandwidthCoverage
	if c == nil || c.Clocks != 4 || c.Known != 0 || c.Added != 2 || c.UniqueProofs[unclassifiedSustained] != 1 || r.SelectionOutcomes.AppliedReceipts != 0 {
		t.Fatalf("bad comparison %+v", c)
	}
	opts.Reconstruct = true
	if _, err = ReplayRewards(archive, t.TempDir(), opts); err == nil {
		t.Fatal("synthetic clock accepted")
	}
}

func TestUnclassifiedRequiresPurposeAndScopeSupport(t *testing.T) {
	dir := t.TempDir()
	e := unknownDelivery(t, "bulk.example", 5)
	putStoredEvents(t, dir, e)
	engine := new(AdviceEngine)
	status := smartexternal.Status{Identity: smartexternal.Identity{CoreVersion: e.CoreVersion, RuntimeID: e.Traffic.RuntimeID, ConfigurationID: e.Traffic.ConfigurationID}}
	for _, flags := range [][3]bool{{}, {true, false, true}, {false, true, true}, {true, true, false}, {true, true, true}, {true, true, false}, {true, false, false}} {
		status.SupportsRequestPolicy, status.SupportsEvidenceScope = flags[0], flags[1]
		status.SupportsProofID = flags[2]
		supported := flags[0] && flags[1]
		a, err := engine.UpdateForController(dir, e.ReceivedAt, status)
		if err != nil || len(a.BandwidthRows) != 1 {
			t.Fatalf("missing profile: %v", err)
		}
		row := a.BandwidthRows[0]
		if (row.Points > 0) != supported || (row.Bandwidth != nil) != supported {
			t.Fatalf("policy support=%t: %+v", supported, row)
		}
		if supported {
			if row.Bandwidth.Qualification != unclassifiedSustained || row.Points != row.Bandwidth.points(row.EvidenceAt, a.AsOf) {
				t.Fatal("qualification or audit mismatch")
			}
			snapshot := a.applySnapshot(status.Identity, 0, a.BandwidthRows)
			raw, err := json.Marshal(snapshot)
			if err != nil || len(snapshot.Entries) != 1 || snapshot.Entries[0].EvidenceKind != unclassifiedSustained || strings.Contains(string(raw), "qualification") {
				t.Fatal("audit leaked into snapshot")
			}
			if got := snapshot.Entries[0].ProofID; flags[2] && (got == "" || got != row.Bandwidth.ProofID) ||
				!flags[2] && (got != "" || strings.Contains(string(raw), "bandwidth_proof_id")) {
				t.Fatal("proof ID must match the audit and be negotiated independently")
			}
		}
	}
}

func TestUnclassifiedIsolationAndFloor(t *testing.T) {
	// A related host, another protocol, or a new configuration cannot supply
	// the fifth tick. A separate node cannot boost an unclassified score.
	first := unknownDelivery(t, "a.example.org", 4)
	for _, alter := range []func(*Event){
		func(e *Event) { e.Destination = "b.example.org" },
		func(e *Event) { e.Network = "udp" },
		func(e *Event) { e.Traffic.ConfigurationID = "replacement" },
		func(e *Event) { e.Traffic.Chains[0] = "other" },
	} {
		next := unknownDelivery(t, "a.example.org", 5)
		next.Traffic.Windows = next.Traffic.Windows[4:]
		next.Traffic.BatchSequence = 2
		alter(&next)
		if c := buildBandwidthCandidates(candidateTestBatches(first, next), serviceResolver{}, defaultHostRoles(), next.ReceivedAt, nil); len(c) > 0 {
			t.Fatal("mixed scope qualified")
		}
	}
	a := unknownDelivery(t, "a.example.org", 5)
	b := unknownDelivery(t, "a.example.org", 5)
	b.Traffic.BatchSequence = 2
	b.Traffic.Chains[0] = "peer"
	for i := range b.Traffic.Windows {
		b.Traffic.Windows[i].Download = 12_000_000
	}
	now := a.ReceivedAt
	candidates := buildBandwidthCandidates(candidateTestBatches(a, b), serviceResolver{}, defaultHostRoles(), now, nil)
	if len(candidates) != 2 {
		t.Fatal(candidates)
	}
	for _, c := range candidates {
		if c.Comparison != nil || c.RelativeBonus != 0 {
			t.Fatal("relative boost on unclassified evidence")
		}
	}
	for i := range a.Traffic.Windows {
		a.Traffic.Windows[i].Download = 1_100_000
	}
	batches := candidateTestBatches(a)
	advice := buildAdvice(batches, serviceResolver{}, now, nil)
	advice.scoreBandwidth(buildBandwidthCandidates(batches, serviceResolver{}, defaultHostRoles(), now, nil))
	if len(advice.BandwidthRows) != 1 || advice.BandwidthRows[0].Bandwidth == nil || advice.BandwidthRows[0].Points != 0 || advice.BandwidthRows[0].RawPoints != 0 {
		t.Fatal("floor violated")
	}
}

func TestCoverageSkipsGapAndUnconfirmedClocks(t *testing.T) {
	start := capabilityClock
	applied := true
	m := DecisionManifest{Mode: "apply", At: start, SnapshotAppliedAtAck: &applied}
	snapshots := []ReplaySnapshot{{DecisionManifest: m, Complete: true}, {DecisionManifest: m, Complete: false}}
	m.At = start.Add(33 * time.Minute)
	snapshots = append(snapshots, ReplaySnapshot{DecisionManifest: m, Complete: true})
	c, err := compareBandwidthCoverage(snapshots, nil, nil, []time.Time{start}, serviceResolver{}, ReplayOptions{Since: start, Until: start.Add(time.Hour)})
	if err != nil || c.Clocks != 1 || c.ExcludedGaps != 1 || c.Added != 0 {
		t.Fatalf("gap or incomplete clock: %+v %v", c, err)
	}
}
