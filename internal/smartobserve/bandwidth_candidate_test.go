package smartobserve

import (
	"math"
	"slices"
	"testing"
	"time"

	"localclash/internal/smartexternal"
)

const candidateTestSource = "192.0.2.10"
const candidateTestHost = "static.figma.com"

func candidateTestPart(t *testing.T, batch, index, count uint64, source, host, exit string, received time.Time, windows ...TrafficWindow) Event {
	t.Helper()
	e, err := Parse(scopedRewardPart(t, batch, index, count, source, host, "tcp", "config", windows...), received, "test", "")
	if err != nil {
		t.Fatal(err)
	}
	e.At = received
	e.Traffic.Chains[0] = exit
	return *e
}

func candidateTestBatches(parts ...Event) map[string][]Event {
	batches := map[string][]Event{}
	for _, e := range parts {
		key := trafficBatchKey(e)
		batches[key] = append(batches[key], e)
	}
	return batches
}

func requireCandidatePoints(t *testing.T, points, want float64) {
	t.Helper()
	if math.Abs(points-want) > 1e-12 {
		t.Fatalf("points %.12f, want %.12f", points, want)
	}
}

func TestBandwidthCandidateUsesObservedJudgeHost(t *testing.T) {
	w := trafficWindow(t, 1, 0, 4_000_000)
	other := w
	other.Download = 3_000_000
	control := w
	control.Download = 200_000_000
	tiny := w
	tiny.Download = 700_000
	judge := candidateTestPart(t, 1, 0, 4, candidateTestSource, candidateTestHost, "exit", w.At, w)
	secondJudge := candidateTestPart(t, 1, 1, 4, candidateTestSource, "s3-alpha.figma.com", "exit", w.At, other)
	nonJudge := candidateTestPart(t, 1, 2, 4, candidateTestSource, "www.figma.com", "exit", w.At, control)
	otherSource := candidateTestPart(t, 1, 3, 4, "192.0.2.11", candidateTestHost, "exit", w.At, tiny)
	batches := candidateTestBatches(judge, secondJudge, nonJudge, otherSource)
	resolver := serviceResolver{}
	got := buildBandwidthCandidates(batches, resolver, defaultHostRoles(), w.At, nil)
	if len(got) != 2 {
		t.Fatalf("candidate hosts = %+v", got)
	}
	legacy := buildAdvice(batches, resolver, w.At, nil)
	for _, p := range got {
		if len(p.Hosts) != 1 {
			t.Fatalf("candidate requires a single exact host: %+v", p)
		}
		host := p.Hosts[0]
		if p.SourceIP != candidateTestSource || p.ID != findAdvice(t, legacy, candidateTestSource, host).ID || p.Comparison != nil || p.RelativeBonus != 0 {
			t.Fatalf("candidate lost exact source, host or legacy entry identity: %+v", p)
		}
		want, id := w.Download, judge.ID
		if host == secondJudge.Destination {
			want, id = other.Download, secondJudge.ID
		} else if host != judge.Destination {
			t.Fatalf("non-judge host received an award: %s", host)
		}
		if p.Evidence.DownloadBytes != want || !slices.Equal(p.EventIDs, []string{id}) || p.ScoringBytesPerSecond != float64(want) || p.Confidence != .20 {
			t.Fatalf("other host or source contributed to the proof: %+v", p)
		}
		requireCandidatePoints(t, p.Points, .60*math.Log(float64(want)/1e6)/math.Log(20)*.20)
	}
}

func TestBandwidthCandidateNormalizesAndQualifiesDelivery(t *testing.T) {
	for _, tc := range []struct {
		name     string
		duration string
		wall     time.Duration
		bytes    int64
		rate     float64
	}{
		{"small receipt", "250ms", 250 * time.Millisecond, 999_999, 0},
		{"exact speed floor", "250ms", 250 * time.Millisecond, 1_000_000, 0},
		{"long tick below floor", "4s", 4 * time.Second, 2_000_000, 0},
		{"floor short tail to one second", "250ms", 250 * time.Millisecond, 2_000_000, 2_000_000},
		{"use measured duration", "4s", 4 * time.Second, 8_000_000, 2_000_000},
		{"accept minor clock slew", "1s", time.Second + 500*time.Microsecond, 2_000_000, 2_000_000 / 1.0005},
		{"reject contradictory clocks", "250ms", time.Second, 8_000_000, 0},
		{"cap the score with measured speed intact", "1s", time.Second, 100_000_000, 100_000_000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := trafficWindow(t, 1, 0, tc.bytes)
			w.At, w.Duration = w.Start.Add(tc.wall), tc.duration
			p := candidateTestPart(t, 1, 0, 1, candidateTestSource, candidateTestHost, "exit", w.At, w)
			got := buildBandwidthCandidates(candidateTestBatches(p), serviceResolver{}, defaultHostRoles(), w.At, nil)
			if tc.rate == 0 {
				if len(got) != 0 {
					t.Fatalf("unqualified delivery received an award: %+v", got)
				}
				return
			}
			if len(got) != 1 || math.Abs(got[0].ScoringBytesPerSecond-tc.rate) > 1e-6 {
				t.Fatalf("normalized delivery = %+v, want %f bytes/s", got, tc.rate)
			}
			requireCandidatePoints(t, got[0].Points, .12*math.Log(min(tc.rate/1e6, 20))/math.Log(20))
		})
	}
}

func TestBandwidthCandidateConfidenceAndOldestTickClock(t *testing.T) {
	for _, scale := range []struct {
		ticks      int
		confidence float64
	}{{1, .20}, {5, .45}, {10, .65}} {
		var ws []TrafficWindow
		for i := 1; i <= scale.ticks; i++ {
			ws = append(ws, trafficWindow(t, uint64(i), 0, 20_000_000))
		}
		first, last := ws[0], ws[len(ws)-1]
		idle := trafficWindow(t, last.Sequence+1, 0, 0)
		p := candidateTestPart(t, 1, 0, 1, candidateTestSource, candidateTestHost, "exit", idle.At, append(ws, idle)...)
		batches := candidateTestBatches(p)
		got := buildBandwidthCandidates(batches, serviceResolver{}, defaultHostRoles(), idle.At, nil)
		if len(got) != 1 || got[0].Evidence.Ticks != scale.ticks || got[0].Confidence != scale.confidence {
			t.Fatalf("scale %d selected %+v", scale.ticks, got)
		}
		c := got[0]
		if !c.EvidenceStart.Equal(first.Start) || !c.EvidenceAt.Equal(first.At) || !c.Evidence.At.Equal(last.At) || !c.ExpiresAt.Equal(first.At.Add(smartexternal.Lifetime)) || c.BurstRate != 20 {
			t.Fatalf("scale %d refreshed or altered proof clock: %+v", scale.ticks, c)
		}
		if scale.ticks == 1 && c.SustainedRate != nil || scale.ticks > 1 && (c.SustainedRate == nil || *c.SustainedRate != 20) {
			t.Fatalf("scale %d has incorrect sustained rate: %+v", scale.ticks, c.SustainedRate)
		}
		requireCandidatePoints(t, c.RawPoints, .60*scale.confidence)
		requireCandidatePoints(t, c.Points, c.RawPoints*math.Exp2(-idle.At.Sub(first.At).Seconds()/smartexternal.HalfLife.Seconds()))
		expired := last.At.Add(smartexternal.Lifetime)
		original := collectBandwidthCandidates(batches, serviceResolver{}, defaultHostRoles(), expired, nil)
		if len(original) == 0 || len(scoreBandwidthCandidates(original, expired)) != 0 {
			t.Fatalf("scale %d should remain available only as history: %+v", scale.ticks, original)
		}
	}
}

func TestBandwidthCandidateLongProofUsesLowerMedian(t *testing.T) {
	var ws []TrafficWindow
	for i := 1; i <= 10; i++ {
		bytes := int64(1_000)
		if i == 1 {
			bytes = 100_000_000
		}
		ws = append(ws, trafficWindow(t, uint64(i), 0, bytes))
	}
	now := ws[9].At
	p := candidateTestPart(t, 1, 0, 1, candidateTestSource, candidateTestHost, "exit", now, ws...)
	got := collectBandwidthCandidates(candidateTestBatches(p), serviceResolver{}, defaultHostRoles(), now, nil)
	if len(got) != 1 || got[0].Evidence.Ticks != 1 {
		t.Fatalf("one spike with drips received persistent credit: %+v", got)
	}
	for i := range ws {
		ws[i].Download = 2_000_000
		if i%2 == 0 {
			ws[i].Download = 100_000_000
		}
	}
	p = candidateTestPart(t, 1, 0, 1, candidateTestSource, candidateTestHost, "exit", now, ws...)
	got = collectBandwidthCandidates(candidateTestBatches(p), serviceResolver{}, defaultHostRoles(), now, nil)
	for _, c := range got {
		if c.Evidence.Ticks == 10 {
			if c.Evidence.BytesPerSecond != 51_000_000 || c.ScoringBytesPerSecond != 2_000_000 {
				t.Fatalf("averaged away the lower median or lost observed rate: %+v", c)
			}
			requireCandidatePoints(t, c.RawPoints, .60*.65*math.Log(2)/math.Log(20))
			return
		}
	}
	t.Fatal("missing qualified 10-tick observation")
}

func TestBandwidthCandidateWaitsForWholeBatchAndUniqueHostTick(t *testing.T) {
	w := trafficWindow(t, 1, 0, 10_000_000)
	first := candidateTestPart(t, 1, 0, 2, candidateTestSource, candidateTestHost, "exit", w.At, w)
	late := w.At.Add(10 * time.Second)
	second := candidateTestPart(t, 1, 1, 2, candidateTestSource, "www.figma.com", "exit", late, w)
	roles, resolver := defaultHostRoles(), serviceResolver{}
	for _, batch := range []map[string][]Event{candidateTestBatches(first), candidateTestBatches(first, second)} {
		if got := buildBandwidthCandidates(batch, resolver, roles, w.At, nil); len(got) != 0 {
			t.Fatalf("incomplete or future batch scored: %+v", got)
		}
	}
	got := buildBandwidthCandidates(candidateTestBatches(first, second), resolver, roles, late, nil)
	if len(got) != 1 || !got[0].Evidence.ReceivedAt.Equal(late) || !got[0].EvidenceAt.Equal(w.At) {
		t.Fatalf("late part did not retain both source and receipt clocks: %+v", got)
	}
	second.Destination = candidateTestHost
	if got := buildBandwidthCandidates(candidateTestBatches(first, second), resolver, roles, late, nil); len(got) != 0 {
		t.Fatalf("duplicate scope/tick was counted: %+v", got)
	}
}

func TestBandwidthCandidateRequiresExactProxyEvidenceScope(t *testing.T) {
	w := trafficWindow(t, 1, 0, 20_000_000)
	for _, test := range []struct {
		name   string
		change func(*Event)
	}{
		{"unidentified runtime", func(e *Event) { e.Traffic.RuntimeID = "" }},
		{"unidentified configuration", func(e *Event) { e.Traffic.ConfigurationID = "" }},
		{"unidentified core", func(e *Event) { e.CoreVersion = "" }},
		{"unknown source", func(e *Event) { e.SourceIP = "" }},
		{"router loopback", func(e *Event) { e.SourceIP = "127.0.0.1" }},
		{"direct hop", func(e *Event) { e.Traffic.Chains[0] = "direct" }},
		{"missing hop", func(e *Event) { e.Traffic.Chains[1] = "" }},
		{"missing protocol", func(e *Event) { e.Network = "" }},
		{"missing family", func(e *Event) { e.AddressFamily = "" }},
		{"missing raw event ID", func(e *Event) { e.ID = "" }},
	} {
		t.Run(test.name, func(t *testing.T) {
			part := candidateTestPart(t, 1, 0, 1, candidateTestSource, candidateTestHost, "exit", w.At, w)
			test.change(&part)
			if got := buildBandwidthCandidates(candidateTestBatches(part), serviceResolver{}, defaultHostRoles(), w.At, nil); len(got) != 0 {
				t.Fatalf("invalid evidence scope scored: %+v", got)
			}
		})
	}
}

func TestBandwidthCandidateRevokesOnlyMatchingHostAndNeedsNewProof(t *testing.T) {
	old := trafficWindow(t, 1, 0, 20_000_000)
	fresh := trafficWindow(t, 3, 0, 4_000_000)
	judge := candidateTestPart(t, 1, 0, 2, candidateTestSource, candidateTestHost, "exit", old.At, old)
	otherHost := "s3-alpha.figma.com"
	other := candidateTestPart(t, 1, 1, 2, candidateTestSource, otherHost, "exit", old.At, old)
	newDelivery := candidateTestPart(t, 2, 0, 1, candidateTestSource, candidateTestHost, "exit", fresh.At, fresh)
	id := smartexternal.Identity{RuntimeID: judge.Traffic.RuntimeID, CoreVersion: judge.CoreVersion, ConfigurationID: judge.Traffic.ConfigurationID}
	r := smartexternal.Revocation{SourceIP: candidateTestSource, Destination: candidateTestHost, AddressFamily: "ipv4", Network: "tcp", Node: "exit", Group: "smart", At: old.At.Add(time.Millisecond), Until: fresh.At.Add(time.Second)}
	revocations := map[smartexternal.Identity][]smartexternal.Revocation{id: {r}}
	roles, resolver := defaultHostRoles(), serviceResolver{}
	batches := candidateTestBatches(judge, other, newDelivery)
	got := buildBandwidthCandidates(batches, resolver, roles, fresh.At, revocations)
	if len(got) != 1 || got[0].Hosts[0] != otherHost || !slices.Equal(got[0].EventIDs, []string{other.ID}) {
		t.Fatalf("withdrawal lost host scope or retained affected evidence: %+v", got)
	}
	revocations[id][0].Until = fresh.At
	got = buildBandwidthCandidates(batches, resolver, roles, fresh.At, revocations)
	if len(got) != 2 {
		t.Fatalf("new proof did not recover after the hold: %+v", got)
	}
	for _, p := range got {
		if p.Hosts[0] == candidateTestHost && (!p.EvidenceAt.Equal(fresh.At) || !slices.Equal(p.EventIDs, []string{newDelivery.ID})) {
			t.Fatalf("the end of a hold restored the older proof: %+v", p)
		}
	}
}

func TestBandwidthCandidateRelativeBonusUsesStrongestQualifiedPeerAndOldestClock(t *testing.T) {
	ow := trafficWindow(t, 4, 0, 12_000_000)
	strong := trafficWindow(t, 3, 0, 10_000_000)
	weak := trafficWindow(t, 2, 0, 8_000_000)
	otherScope := ow
	otherScope.Download = 10_000_000
	now := ow.At
	judge := candidateTestPart(t, 1, 0, 1, candidateTestSource, candidateTestHost, "fast", now, ow)
	peer := candidateTestPart(t, 2, 0, 1, candidateTestSource, candidateTestHost, "peer", now, strong)
	weaker := candidateTestPart(t, 3, 0, 1, candidateTestSource, candidateTestHost, "weaker", now, weak)
	source := candidateTestPart(t, 4, 0, 1, "192.0.2.11", candidateTestHost, "borrowed", now, otherScope)
	host := candidateTestPart(t, 5, 0, 1, candidateTestSource, "s3-alpha.figma.com", "other-host", now, otherScope)
	roles, resolver := defaultHostRoles(), serviceResolver{}
	takeFast := func(batches map[string][]Event, clock time.Time) BandwidthCandidate {
		t.Helper()
		for _, c := range buildBandwidthCandidates(batches, resolver, roles, clock, nil) {
			if c.Chains[0] == "fast" {
				return c
			}
		}
		t.Fatal("no candidate for fast exit")
		return BandwidthCandidate{}
	}
	base := takeFast(candidateTestBatches(judge, source, host), now)
	if base.RelativeBonus != 0 || base.Comparison != nil || !base.EvidenceAt.Equal(now) {
		t.Fatalf("a peer from a different source or host affected the award: %+v", base)
	}
	batches := candidateTestBatches(judge, peer, weaker, source, host)
	got := takeFast(batches, now)
	bonus := .15 * (12. - 10.) / (12. + 10.)
	if got.Comparison == nil || got.Comparison.Scope.Chains[0] != "peer" || !got.EvidenceAt.Equal(strong.At) || !got.Evidence.EvidenceAt.Equal(ow.At) || !slices.Equal(got.EventIDs, sortedUnique([]string{judge.ID, peer.ID})) {
		t.Fatalf("missing strongest comparable peer or oldest evidence clock: %+v", got)
	}
	requireCandidatePoints(t, got.RelativeBonus, bonus)
	requireCandidatePoints(t, got.RawPoints, base.RawPoints*(1+bonus))
	requireCandidatePoints(t, got.Points, got.RawPoints*math.Exp2(-now.Sub(strong.At).Seconds()/smartexternal.HalfLife.Seconds()))
	got = takeFast(batches, strong.At.Add(smartexternal.Lifetime))
	if got.RelativeBonus != 0 || got.Comparison != nil || !got.EvidenceAt.Equal(ow.At) {
		t.Fatalf("expired peer continued to boost the award: %+v", got)
	}
}
