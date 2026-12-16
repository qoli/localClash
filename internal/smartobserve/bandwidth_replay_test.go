package smartobserve

import (
	"math"
	"testing"
	"time"

	"localclash/internal/smartexternal"
)

func replayExit(frame BandwidthReplayFrame, id smartexternal.Identity, network string, chain ...string) *BandwidthReplayRow {
	key := capabilityExitID(id, network, chain, "")
	for _, row := range frame.Rows {
		if row.ExitID == key {
			return &row
		}
	}
	return nil
}

func TestBandwidthReplayComparesModelsAtSameClockWithoutRequiringDecision(t *testing.T) {
	archive, inputs := t.TempDir(), t.TempDir()
	start := capabilityClock
	batches, legacy := decisionInputs(t, start)
	advice, snapshot := decisionAdvice(start, batches)
	history := decisionHistory{}
	for _, d := range history.record(advice, snapshot) {
		if d.Chains[0] != "A" {
			continue
		}
		message, err := decisionMessage(d)
		if err != nil {
			t.Fatal(err)
		}
		writeArchive(t, archive, "mihomo-shadow.jsonl", map[string]any{"kind": "log", "received_at": start, "message": message})
	}
	var windows []TrafficWindow
	for i := 1; i <= 10; i++ {
		windows = append(windows, shadowWindowAt(start.Add(time.Duration(i)*time.Second), uint64(6+i), 20_000_000, 7))
	}
	high := shadowTestPart(t, 7, 0, 1, "static.figma.com", "192.0.2.10", "tcp", []string{"bulk", "smart", "app"}, windows...)
	zero := shadowTestPart(t, 8, 0, 1, "static.figma.com", "192.0.2.10", "tcp", []string{"zero", "smart", "app"}, shadowWindowAt(start.Add(15*time.Second), 17, 0, 0))
	writeShadowArchive(t, archive, append(legacy, high, zero)...)
	r, err := ReplayQuality(archive, inputs, ShadowReplayOptions{Since: start, Until: start.Add(time.Minute), IncludeFrames: true})
	if err != nil {
		t.Fatal(err)
	}
	comparison := r.BandwidthComparison
	if comparison.Clocks != 3 || len(comparison.Frames) != 3 || len(comparison.Models) != 4+len(bandwidthHistoryModels) || comparison.CandidateWinnerChanges != nil || r.RecordedReference.CompleteDecisions != 1 {
		t.Fatal(comparison)
	}
	old := replayExit(comparison.Frames[0], snapshot.Identity, "tcp", "A", "smart", "app")
	if old == nil || !old.RecordedRelativeDecision || old.Scores[smartexternal.RelativeModel].Points <= .16 || old.Scores[bandwidthModel] != nil || old.Scores[bandwidthTieredDecayModel] != nil {
		t.Fatalf("legacy formula was not recomputed or an unknown bandwidth score became zero: %+v", old)
	}
	id := capabilityScope().Identity
	if replayExit(comparison.Frames[0], id, "tcp", "bulk", "smart", "app") != nil {
		t.Fatal("bulk sample appeared before the batch receipt")
	}
	bulk := replayExit(comparison.Frames[1], id, "tcp", "bulk", "smart", "app")
	if bulk == nil || bulk.RecordedRelativeDecision || bulk.Scores[smartexternal.RelativeModel].Points != 0 || bulk.Scores[capabilityReplayModel].Points <= 0 {
		t.Fatalf("unrecorded bulk evidence was not compared on the common clock: %+v", bulk)
	}
	if c := bulk.Scores[bandwidthModel]; c == nil || c.Points < .3 || c.Evidence.Ticks != 10 || c.Evidence.ScoringBytesPerSecond != 20_000_000 || !c.Evidence.ReceivedAt.Equal(high.ReceivedAt) {
		t.Fatalf("missing sustained evidence: %+v", c)
	}
	neutral := replayExit(comparison.Frames[1], id, "tcp", "zero", "smart", "app")
	if neutral == nil || neutral.Scores[smartexternal.RelativeModel] != nil || neutral.Scores[bandwidthModel].Points != 0 || neutral.Scores[bandwidthTieredDecayModel].Points != 0 {
		t.Fatalf("an observed zero was replaced with missing: %+v", neutral)
	}
	if comparison.BandwidthPositiveWithoutDecision == 0 || comparison.StrongestBandwidthWithoutDecision == nil || comparison.StrongestBandwidthWithoutDecision.ExitID != bulk.ExitID {
		t.Fatalf("summary omitted unrecorded bandwidth: %+v", comparison)
	}
	for _, model := range comparison.Models {
		if model.Positive+model.Neutral+model.Missing != comparison.ExitObservations || len(model.Thresholds) != len(bandwidthReplayThresholds) {
			t.Fatal(model)
		}
		for i, threshold := range model.Thresholds {
			if threshold.MinimumPoints != bandwidthReplayThresholds[i] || threshold.Eligible+threshold.BelowThreshold != model.Positive || i == 0 && threshold.BelowThreshold != 0 || i > 0 && threshold.Eligible > model.Thresholds[i-1].Eligible {
				t.Fatal(model)
			}
		}
	}
}

func TestBandwidthReplayHistoryHasHardExpiryAndKeepsEarliestReceipt(t *testing.T) {
	archive, inputs := t.TempDir(), t.TempDir()
	proofAt := capabilityClock.Add(-30 * time.Minute)
	bulk := shadowTestPart(t, 1, 0, 1, "static.figma.com", "192.0.2.1", "tcp", []string{"exit", "smart"}, shadowWindowAt(proofAt, 1, 20_000_000, 1))
	duplicate := bulk
	duplicate.ReceivedAt = proofAt.Add(90 * time.Minute)
	weak := shadowTestPart(t, 2, 0, 1, "static.figma.com", "192.0.2.1", "tcp", []string{"exit", "smart"}, shadowWindowAt(proofAt.Add(100*time.Minute), 2, 8_000, 2))
	writeShadowArchive(t, archive, duplicate, weak, bulk)
	until := proofAt.Add(bandwidthHistoryLifetime)
	r, err := ReplayQuality(archive, inputs, ShadowReplayOptions{Since: capabilityClock, Until: until, IncludeFrames: true})
	if err != nil {
		t.Fatal(err)
	}
	c := r.BandwidthComparison
	first := replayExit(c.Frames[0], capabilityScope().Identity, "tcp", "exit", "smart")
	if first == nil || first.Scores[bandwidthModel] != nil {
		t.Fatalf("a 30-minute-old proof earned a live reward: %+v", first)
	}
	for _, model := range bandwidthHistoryModels {
		f := first.Scores[model.name]
		want := .25 * .12 * math.Exp2(-float64(30*time.Minute)/float64(model.halfLife))
		if f == nil || !f.Historical || math.Abs(f.Points-want) > 1e-12 || !f.Evidence.SourceClock.Equal(proofAt) {
			t.Fatalf("incorrect historical score for %s: %+v want %.12f", model.name, f, want)
		}
		prior := replayExit(c.Frames[len(c.Frames)-2], capabilityScope().Identity, "tcp", "exit", "smart").Scores[model.name]
		if prior == nil || prior.Evidence.ID != f.Evidence.ID || !prior.Evidence.ReceivedAt.Equal(bulk.ReceivedAt) || prior.Points >= f.Points {
			t.Fatalf("later receipt or weak traffic refreshed old proof: %+v", prior)
		}
		if last := replayExit(c.Last, capabilityScope().Identity, "tcp", "exit", "smart"); last != nil && last.Scores[model.name] != nil {
			t.Fatalf("proof still alive at hard expiry: %+v", last)
		}
	}
}

func TestBandwidthReplayHistoryCannotRecoverWithdrawnOrFailedScope(t *testing.T) {
	archive, inputs := t.TempDir(), t.TempDir()
	start := capabilityClock
	proofAt := start.Add(-10 * time.Minute)
	base := capabilityScope().Identity
	other := base
	other.ConfigurationID = "another-configuration"
	var traffic []Event
	for i, scope := range []struct {
		host, node, config string
	}{
		{"static.figma.com", "revoked", base.ConfigurationID},
		{"static.figma.com", "revoked", other.ConfigurationID},
		{"release-assets.githubusercontent.com", "exit", base.ConfigurationID},
		{"release-assets.githubusercontent.com", "exit", other.ConfigurationID},
	} {
		sequence := uint64(i + 1)
		e := shadowTestPart(t, sequence, 0, 1, scope.host, "192.0.2.1", "tcp", []string{scope.node, "smart"}, shadowWindowAt(proofAt, sequence, 20_000_000, sequence))
		e.Traffic.ConfigurationID = scope.config
		traffic = append(traffic, e)
	}
	revokedAt := start.Add(40 * time.Second)
	rev := Event{SchemaVersion: 1, Event: "external_reward_revoked", RuntimeID: base.RuntimeID, ConfigurationID: base.ConfigurationID, CoreVersion: base.CoreVersion,
		At: revokedAt, ReceivedAt: start.Add(70 * time.Second), Revocation: &smartexternal.Revocation{
			SourceIP: "192.0.2.1", AddressFamily: "ipv4", Destination: "static.figma.com", Network: "tcp", Group: "smart", Node: "revoked", At: revokedAt, Until: start.Add(80 * time.Second), Reason: "confirmed_failure",
		}}
	writeShadowArchive(t, archive, append(traffic, rev)...)
	writeShadowDemands(t, inputs, shadowDemand("later-same-scope-failure", start.Add(95*time.Second)))
	r, err := ReplayQuality(archive, inputs, ShadowReplayOptions{Since: start, Until: start.Add(10 * time.Minute), IncludeFrames: true})
	if err != nil {
		t.Fatal(err)
	}
	c := r.BandwidthComparison
	for _, model := range bandwidthHistoryModels {
		for _, node := range []string{"revoked", "exit"} {
			for _, i := range []int{0, 2} {
				row := replayExit(c.Frames[i], base, "tcp", node, "smart")
				if row == nil || row.Scores[model.name] == nil || row.Scores[model.name].Points <= 0 {
					t.Fatalf("%s disappeared before negative evidence was available at %s", node, c.Frames[i].At)
				}
			}
			for i := 4; i < len(c.Frames); i++ {
				row := replayExit(c.Frames[i], base, "tcp", node, "smart")
				if row != nil && row.Scores[model.name] != nil && row.Scores[model.name].Points > 0 {
					t.Fatalf("%s historical proof survived withdrawal at %s: %+v", node, c.Frames[i].At, row)
				}
			}
			row := replayExit(c.Last, other, "tcp", node, "smart")
			if row == nil || row.Scores[model.name] == nil || row.Scores[model.name].Points <= 0 {
				t.Fatalf("%s failure contaminated a different configuration: %+v", node, row)
			}
		}
	}
}

func TestBandwidthReplayHistoryAddsDelayedWholeBatchUsingSourceClock(t *testing.T) {
	archive, inputs := t.TempDir(), t.TempDir()
	start := capabilityClock
	firstAt := start.Add(-20 * time.Minute)
	chain := []string{"exit", "smart"}
	first := shadowTestPart(t, 1, 0, 1, "static.figma.com", "192.0.2.1", "tcp", chain,
		shadowWindowAt(firstAt, 1, 20_000_000, 1), shadowWindowAt(firstAt.Add(time.Second), 2, 20_000_000, 1))
	middle := shadowTestPart(t, 2, 0, 2, "static.figma.com", "192.0.2.1", "tcp", chain, shadowWindowAt(firstAt.Add(2*time.Second), 3, 20_000_000, 1))
	last := shadowTestPart(t, 3, 0, 1, "static.figma.com", "192.0.2.1", "tcp", chain,
		shadowWindowAt(firstAt.Add(3*time.Second), 4, 20_000_000, 1), shadowWindowAt(firstAt.Add(4*time.Second), 5, 20_000_000, 1))
	late := shadowTestPart(t, 2, 1, 2, "ignored.example", "192.0.2.2", "tcp", chain, shadowWindowAt(firstAt.Add(2*time.Second), 3, 0, 0))
	late.ReceivedAt = start.Add(40 * time.Second)
	writeShadowArchive(t, archive, first, middle, last, late)
	r, err := ReplayQuality(archive, inputs, ShadowReplayOptions{Since: start, Until: start.Add(time.Minute), IncludeFrames: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, model := range bandwidthHistoryModels {
		firstScore := replayExit(r.BandwidthComparison.Frames[0], capabilityScope().Identity, "tcp", chain...).Scores[model.name]
		row := replayExit(r.BandwidthComparison.Last, capabilityScope().Identity, "tcp", chain...)
		proof := row.Scores[model.name].Evidence
		if firstScore == nil || firstScore.Evidence.Ticks != 1 || proof.Ticks != 5 || !proof.SourceClock.Equal(firstAt) || !proof.ReceivedAt.Equal(late.ReceivedAt) || row.Scores[bandwidthModel] != nil {
			t.Fatalf("delayed batch crossed availability or refreshed a source clock: %+v", row)
		}
	}
}
