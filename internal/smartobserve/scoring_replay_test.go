package smartobserve

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"
)

func TestCapabilityReplayComparesSameClockAndKeepsMissingUnknown(t *testing.T) {
	in := shadowTestInputs(t)
	e := highBandwidthEvent(t, "static.figma.com")
	e.Traffic.Windows[0].Download = 3_869
	d := ReplayRow{RewardDecision: RewardDecision{DecisionRecord: DecisionRecord{DecisionID: "slow-positive", At: e.ReceivedAt, Identity: capabilityScope().Identity, Network: e.Network, Chains: e.Traffic.Chains, Points: .048122970203132207}}}
	d.RuntimeID, d.ConfigurationID, d.CoreVersion = "runtime", "configuration", e.CoreVersion
	d2 := d
	d2.DecisionID = "not-yet-received"
	d2.At = e.At
	d3 := d
	d3.DecisionID = "different-exit"
	d3.Chains = []string{"unobserved", "smart"}
	r, err := compareCapabilityReplay([]Event{e}, nil, nil, in, Filter{}, []ReplayRow{d, d2, d3}, true)
	if err != nil {
		t.Fatal(err)
	}
	if r.Compared != 1 || r.Missing != 2 || r.Changed != 1 || r.CandidatePositive != 0 || r.CandidateWinnerChanges != nil {
		t.Fatal(r)
	}
	if r.Rows[0].CandidatePoints == nil || *r.Rows[0].CandidatePoints != 0 || r.Rows[1].CandidatePoints != nil || r.Rows[2].CandidatePoints != nil {
		t.Fatal(r.Rows)
	}
}

func TestCapabilityCalculationLeavesActiveRelativeSnapshotUntouched(t *testing.T) {
	batches, events := decisionInputs(t, capabilityClock)
	_, snapshot := decisionAdvice(capabilityClock, batches)
	before, _ := json.Marshal(snapshot)
	in := shadowTestInputs(t)
	capabilityResult(t, events, in, capabilityClock)
	in.roles = HostRolePolicy{SchemaVersion: 1, Version: "observe-nothing", Rules: []HostRoleRule{}}
	capabilityResult(t, events, in, capabilityClock.Add(30*time.Second))
	_, afterSnapshot := decisionAdvice(capabilityClock, batches)
	after, _ := json.Marshal(afterSnapshot)
	if !reflect.DeepEqual(before, after) || afterSnapshot.Mode != "apply" {
		t.Fatal("shadow roles changed active published weights or applied mode")
	}
}

func TestCapabilityReplayAndQueryKeepSameClockAndChangeEvidence(t *testing.T) {
	archive, storeDir := t.TempDir(), t.TempDir()
	e := highBandwidthEvent(t, "static.figma.com")
	writeShadowArchive(t, archive, e)
	if err := withStore(storeDir, true, func(s *store) error { _, err := s.append([]Event{e}, nil); return err }); err != nil {
		t.Fatal(err)
	}
	until := capabilityClock.Add(33 * time.Minute)
	r, err := ReplayQuality(archive, storeDir, ShadowReplayOptions{Since: e.ReceivedAt, Until: until, IncludeFrames: true})
	if err != nil {
		t.Fatal(err)
	}
	q, err := Query(storeDir, Filter{Since: e.ReceivedAt, Until: until}, until.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(r.Last.CapabilityScoring, q.ShadowQuality.CapabilityScoring) {
		t.Fatal("replay and query scoring differ")
	}
	if r.Last.CapabilityScoring.Rows[0].NetPoints != 0 || r.CandidateWinnerChanges != nil || r.ScoreComparison.CandidateWinnerChanges != nil {
		t.Fatal("expiry or causal boundary wrong")
	}
	found := false
	for _, frame := range r.Frames {
		for _, c := range frame.Changes {
			if c.Kind == "capability_score" && c.PreviousPoints != nil && c.CurrentPoints != nil && *c.CurrentPoints < *c.PreviousPoints {
				found = true
			}
		}
	}
	if !found {
		t.Fatal("missing point change audit")
	}
}
