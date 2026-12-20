package smartobserve

import (
	"math"
	"slices"
	"testing"
	"time"

	"localclash/internal/smartexternal"
)

func TestBandwidthReplayTieredDecayKeepsProofClockAndHardExpiry(t *testing.T) {
	archive, inputs := t.TempDir(), t.TempDir()
	var windows []TrafficWindow
	for i := range 10 {
		windows = append(windows, shadowWindowAt(capabilityClock.Add(time.Duration(i)*time.Second), uint64(i+1), 2_000_000, 1))
	}
	chains := []string{"bulk", "smart"}
	delivery := shadowTestPart(t, 1, 0, 1, candidateTestHost, candidateTestSource, "tcp", chains, windows...)
	writeShadowArchive(t, archive, delivery)
	start := capabilityClock.Add(270 * time.Second)
	end := windows[len(windows)-1].At.Add(smartexternal.Lifetime)
	replay, err := ReplayQuality(archive, inputs, ShadowReplayOptions{Since: start, Until: end, IncludeFrames: true})
	if err != nil {
		t.Fatal(err)
	}
	report := replay.BandwidthComparison
	id := capabilityScope().Identity
	first := replayExit(report.Frames[0], id, "tcp", chains...)
	if first == nil {
		t.Fatal("missing delivery at the common clock")
	}
	current, tiered := first.Scores[bandwidthModel], first.Scores[bandwidthTieredDecayModel]
	if current == nil || tiered == nil || current.Evidence.ID != tiered.Evidence.ID || tiered.Evidence.Ticks != 10 ||
		!tiered.Evidence.ScoreClock.Equal(capabilityClock) || !tiered.Evidence.SourceClock.Equal(capabilityClock) ||
		!tiered.Evidence.ReceivedAt.Equal(delivery.ReceivedAt) {
		t.Fatalf("tiered replay changed the proof or its clock: current %+v, tiered %+v", current, tiered)
	}
	raw := .39 * math.Log(2) / math.Log(20)
	requireCandidatePoints(t, current.Points, raw*math.Exp2(-270.0/1200))
	requireCandidatePoints(t, tiered.Points, raw*math.Exp2(-270.0/180))

	expiryFrame := report.Frames[len(report.Frames)-2]
	atExpiry := replayExit(expiryFrame, id, "tcp", chains...)
	if !expiryFrame.At.Equal(capabilityClock.Add(smartexternal.Lifetime)) || atExpiry == nil {
		t.Fatal("missing frame at the ten-tick proof's hard expiry")
	}
	for _, model := range []string{bandwidthModel, bandwidthTieredDecayModel} {
		if score := atExpiry.Scores[model]; score != nil && score.Evidence != nil && score.Evidence.ID == tiered.Evidence.ID {
			t.Fatalf("%s kept the expired demonstration: %+v", model, score)
		}
		if last := replayExit(report.Last, id, "tcp", chains...); last != nil && last.Scores[model] != nil {
			t.Fatalf("%s kept a fresh score at last tick expiry: %+v", model, last.Scores[model])
		}
	}
	for _, model := range report.Models {
		published := model.Thresholds[len(model.Thresholds)-1]
		switch model.Model {
		case bandwidthModel:
			if published.MinimumPoints != minimumBandwidthReward || published.Eligible != len(report.Frames)-2 {
				t.Fatal(model)
			}
		case bandwidthTieredDecayModel:
			if published.MinimumPoints != minimumBandwidthReward || published.Eligible != 5 ||
				model.HalfLifeByTicks[1] != "2m0s" || model.HalfLifeByTicks[5] != "2m30s" || model.HalfLifeByTicks[10] != "3m0s" ||
				model.RelativeBonusCoverage.FreshProofObservations == 0 || model.RelativeBonusCoverage.WithAlternateExit != 0 {
				t.Fatal(model)
			}
		}
	}
}

func TestBandwidthReplayTieredBonusUsesTheOlderPeerClock(t *testing.T) {
	archive, inputs := t.TempDir(), t.TempDir()
	ownAt := capabilityClock.Add(-16 * time.Second)
	peerAt := ownAt.Add(-9 * time.Second)
	var ownWindows, peerWindows []TrafficWindow
	for i := range 5 {
		elapsed := time.Duration(i) * time.Second
		ownWindows = append(ownWindows, shadowWindowAt(ownAt.Add(elapsed), uint64(10+i), 6_000_000, 2))
		peerWindows = append(peerWindows, shadowWindowAt(peerAt.Add(elapsed), uint64(1+i), 3_000_000, 1))
	}
	own := shadowTestPart(t, 2, 0, 1, candidateTestHost, candidateTestSource, "tcp", []string{"faster", "smart"}, ownWindows...)
	peer := shadowTestPart(t, 1, 0, 1, candidateTestHost, candidateTestSource, "tcp", []string{"peer", "smart"}, peerWindows...)
	writeShadowArchive(t, archive, own, peer)
	replay, err := ReplayQuality(archive, inputs, ShadowReplayOptions{
		Since: capabilityClock, Until: peerAt.Add(smartexternal.Lifetime), IncludeFrames: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	report := replay.BandwidthComparison
	id := capabilityScope().Identity
	first := replayExit(report.Frames[0], id, "tcp", "faster", "smart")
	if first == nil {
		t.Fatal("missing own and peer comparison")
	}
	current, tiered := first.Scores[bandwidthModel], first.Scores[bandwidthTieredDecayModel]
	if current == nil || tiered == nil || current.Evidence.Peer == nil || !current.Evidence.ScoreClock.Equal(peerAt) || tiered.Evidence.Peer == nil || tiered.Evidence.ID != current.Evidence.ID ||
		!tiered.Evidence.SourceClock.Equal(ownAt) || !tiered.Evidence.ScoreClock.Equal(peerAt) || !tiered.Evidence.Peer.SourceClock.Equal(peerAt) ||
		!slices.Equal(tiered.Evidence.Peer.Scope.Chains, peer.Traffic.Chains) {
		t.Fatalf("comparison did not keep the older clock: current %+v, tiered %+v", current, tiered)
	}
	peerRow := replayExit(report.Frames[0], id, "tcp", "peer", "smart")
	if peerRow == nil || tiered.Evidence.Peer.ID != peerRow.Scores[bandwidthTieredDecayModel].Evidence.ID {
		t.Fatalf("peer evidence was not identified: %+v", tiered.Evidence.Peer)
	}
	raw := .27 * math.Log(6) / math.Log(20)
	requireCandidatePoints(t, tiered.Evidence.RelativeBonus, .05)
	requireCandidatePoints(t, tiered.Points, raw*1.05*math.Exp2(-25.0/150))
	last := replayExit(report.Last, id, "tcp", "faster", "smart")
	if last == nil {
		t.Fatal("own proof disappeared with the expired peer")
	}
	score := last.Scores[bandwidthTieredDecayModel]
	if score == nil || score.Evidence.ID != tiered.Evidence.ID || score.Evidence.Peer != nil || !score.Evidence.ScoreClock.Equal(ownAt) {
		t.Fatalf("expired peer affected the own proof: %+v", score)
	}
	for _, model := range report.Models {
		if model.Model == bandwidthTieredDecayModel {
			coverage := model.RelativeBonusCoverage
			if coverage.WithAlternateExit == 0 || coverage.WithComparablePeer == 0 || coverage.WithRelativeBonus == 0 || coverage.ExitObservationsWithRelativeBonus == 0 {
				t.Fatal(model)
			}
		}
	}
}
