package smartobserve

import (
	"bytes"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func rewardPart(t *testing.T, runtime string, batch, index, count uint64, source, host, network string, chains []string, windows ...TrafficWindow) string {
	t.Helper()
	wire := trafficPart(t, runtime, batch, index, count, source, host, network, windows...)
	var e Event
	if err := json.Unmarshal([]byte(strings.TrimPrefix(wire, TrafficPrefix)), &e); err != nil {
		t.Fatal(err)
	}
	e.Traffic.Chains = chains
	data, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	return TrafficPrefix + string(data)
}

func queryRewards(t *testing.T, dir string, filter Filter, at time.Time) Result {
	t.Helper()
	r, err := Query(dir, filter, at)
	if err != nil {
		t.Fatal(err)
	}
	if !r.RewardPolicy.AdvisoryOnly || r.RewardPolicy.Applied {
		t.Fatal("advisory results became applied weights")
	}
	return r
}

func TestBandwidthRewardsSeparateProtocolChainServiceRuntimeAndSourceWindows(t *testing.T) {
	dir := t.TempDir()
	chain := []string{"[SG] exit via [US] relay", "Singapore", "YouTube"}
	w1, w2 := trafficWindow(t, 1, 0, 8_000_000), trafficWindow(t, 2, 0, 10_000_000)
	appendTraffic(t, dir,
		rewardPart(t, "r", 1, 0, 7, "192.0.2.10", "www.figma.com", "tcp", chain, w1, w2),
		rewardPart(t, "r", 1, 1, 7, "192.0.2.10", "static.figma.com", "tcp", chain, trafficWindow(t, 1, 0, 12_000_000), trafficWindow(t, 2, 0, 0)),
		rewardPart(t, "r", 1, 2, 7, "192.0.2.11", "figma.com", "tcp", chain, trafficWindow(t, 2, 0, 50_000_000)),
		rewardPart(t, "r", 1, 3, 7, "192.0.2.10", "figma.com", "udp", chain, trafficWindow(t, 2, 0, 80_000_000)),
		rewardPart(t, "r", 1, 4, 7, "192.0.2.10", "figma.com", "tcp", []string{"other exit", "Singapore", "YouTube"}, trafficWindow(t, 2, 0, 100_000_000)),
		rewardPart(t, "r", 1, 5, 7, "192.0.2.10", "figma.com", "tcp", []string{"YouTube", "Singapore", "[SG] exit via [US] relay"}, trafficWindow(t, 2, 0, 150_000_000)),
		rewardPart(t, "r", 1, 6, 7, "192.0.2.10", "github.com", "tcp", chain, trafficWindow(t, 2, 0, 300_000_000)),
		rewardPart(t, "other-runtime", 1, 0, 1, "192.0.2.10", "figma.com", "tcp", chain, trafficWindow(t, 2, 0, 400_000_000)))
	now := w2.At
	r := queryRewards(t, dir, Filter{}, now)
	if len(r.BandwidthRewards) != 6 {
		t.Fatalf("merged unrelated evidence: %+v", r.BandwidthRewards)
	}
	var shared *BandwidthReward
	for i := range r.BandwidthRewards {
		v := &r.BandwidthRewards[i]
		if v.RuntimeID == "r" && v.Service == "figma.com" && v.Network == "tcp" && reflect.DeepEqual(v.Chains, chain) {
			shared = v
		}
	}
	if shared == nil || shared.RecommendedBonusPoints != 50 || shared.UndecayedBonusPoints != 50 || shared.ObservedSources != 2 || shared.ObservedSourceWindows != 3 || shared.SupportingEvidence.SourceIP != "192.0.2.11" {
		t.Fatalf("summed different sources or chains: %+v", shared)
	}
	// Only this device's aligned first second is 20 MB/s. The two host
	// lifetime peaks (10 + 12), UDP and alternate chains must not be credited.
	r = queryRewards(t, dir, Filter{SourceIP: "192.0.2.10", Target: "", Network: "tcp", Service: "figma.com", Node: chain[0]}, now)
	if len(r.BandwidthRewards) != 3 { // reversed chain and the other runtime also match the exact hop
		t.Fatalf("hop filter lost a full chain: %+v", r.BandwidthRewards)
	}
	found := false
	for _, v := range r.BandwidthRewards {
		if v.RuntimeID != "r" {
			continue
		}
		if !reflect.DeepEqual(v.Chains, chain) {
			continue
		}
		found = true
		proof := v.SupportingEvidence
		if v.UndecayedBonusPoints != 20 || proof.Download != 20_000_000 || proof.Connections != 2 || proof.Sequence != 1 || len(proof.EventIDs) != 2 || !reflect.DeepEqual(proof.Hosts, []string{"static.figma.com", "www.figma.com"}) {
			t.Fatalf("unaligned or untraceable evidence: %+v", v)
		}
		want := 20 * math.Exp2(-1.0/3600)
		if math.Abs(v.RecommendedBonusPoints-want) > 1e-12 || v.Freshness.EvidenceAge != "1s" {
			t.Fatalf("not based on actual window end: %+v", v)
		}
		for _, id := range proof.EventIDs {
			found := false
			if err := withStore(dir, false, func(s *store) error {
				found = s.tx.Bucket(eventBucket).Get([]byte(id)) != nil
				return nil
			}); err != nil || !found {
				t.Fatalf("proof event missing: %s %v", id, err)
			}
		}
	}
	if !found {
		t.Fatal("source-filtered aligned proof is missing")
	}
}

func TestBandwidthRewardsDecaySelectFreshProofWithoutRefreshingHistoricalPeak(t *testing.T) {
	dir := t.TempDir()
	chain := []string{"exit", "smart"}
	old := trafficWindow(t, 1, 0, 20_000_000)
	recent := trafficWindow(t, 2, 0, 8_000_000)
	recent.Start, recent.At = old.Start.Add(2*time.Hour), old.At.Add(2*time.Hour)
	idle := trafficWindow(t, 3, 0, 0)
	idle.Start, idle.At = recent.Start.Add(time.Minute), recent.At.Add(time.Minute)
	low := trafficWindow(t, 4, 0, 1000)
	low.Start, low.At = recent.Start.Add(2*time.Minute), recent.At.Add(2*time.Minute)
	messages := []string{
		rewardPart(t, "r", 1, 0, 1, "192.0.2.10", "figma.com", "tcp", chain, old),
		rewardPart(t, "r", 2, 0, 1, "192.0.2.10", "figma.com", "tcp", chain, recent),
		rewardPart(t, "r", 3, 0, 1, "192.0.2.10", "figma.com", "tcp", chain, idle),
		rewardPart(t, "r", 4, 0, 1, "192.0.2.10", "figma.com", "tcp", chain, low),
	}
	appendTraffic(t, dir, messages...)
	r := queryRewards(t, dir, Filter{}, recent.At)
	v := r.BandwidthRewards[0]
	if v.RecommendedBonusPoints != 8 || v.HistoricalPeak.DownloadRate != 20_000_000 || !v.HistoricalPeak.At.Equal(old.At) || !v.SupportingEvidence.At.Equal(recent.At) || v.FutureSourceWindows != 2 {
		t.Fatalf("freshness did not select the stronger current proof: %+v", v)
	}
	r = queryRewards(t, dir, Filter{}, recent.At.Add(time.Hour))
	v = r.BandwidthRewards[0]
	if v.RecommendedBonusPoints != 4 || v.Freshness.Factor != .5 || v.Freshness.EvidenceAge != "1h0m0s" || !v.SupportingEvidence.At.Equal(recent.At) || !v.LastObservedAt.Equal(low.At) || v.PositiveSourceWindows != 3 || v.PositiveSourceDuration != "3s" {
		t.Fatalf("idle or low traffic refreshed or penalized proof: %+v", v)
	}
	// A caller can inspect another half-life without rewriting the table.
	custom := queryRewards(t, dir, Filter{RewardHalfLife: 4 * time.Hour}, recent.At)
	if custom.RewardPolicy.HalfLife != "4h0m0s" || math.Abs(custom.BandwidthRewards[0].RecommendedBonusPoints-20*math.Exp2(-.5)) > 1e-12 || !custom.BandwidthRewards[0].SupportingEvidence.At.Equal(old.At) {
		t.Fatalf("half-life was not applied to original evidence: %+v", custom.BandwidthRewards)
	}
	// Replaying raw parts must not accumulate points or support counts.
	appendTraffic(t, dir, messages...)
	replayed := queryRewards(t, dir, Filter{}, recent.At.Add(time.Hour))
	if !reflect.DeepEqual(r.BandwidthRewards, replayed.BandwidthRewards) {
		t.Fatal("replayed logs changed the recommendation")
	}
	before, err := os.ReadFile(filepath.Join(dir, "observations.db"))
	if err != nil {
		t.Fatal(err)
	}
	queryRewards(t, dir, Filter{RewardHalfLife: 2 * time.Hour}, recent.At.Add(2*time.Hour))
	after, err := os.ReadFile(filepath.Join(dir, "observations.db"))
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("query-time scoring mutated persistent evidence")
	}
}

func TestBandwidthRewardsMissingFutureAndIncompleteEvidenceStayNeutral(t *testing.T) {
	dir := t.TempDir()
	w := trafficWindow(t, 1, 0, 100_000_000)
	appendTraffic(t, dir,
		rewardPart(t, "r", 1, 0, 3, "192.0.2.10", "figma.com", "tcp", nil, w),
		rewardPart(t, "r", 1, 1, 3, "192.0.2.10", "figma.com", "udp", []string{"future"}, trafficWindow(t, 2, 0, 200_000_000)),
		rewardPart(t, "r", 1, 2, 3, "192.0.2.10", "figma.com", "tcp", []string{"idle"}, trafficWindow(t, 1, 100, 0)),
		rewardPart(t, "r", 2, 0, 2, "192.0.2.10", "figma.com", "tcp", []string{"incomplete"}, trafficWindow(t, 31, 0, 900_000_000)))
	r := queryRewards(t, dir, Filter{}, w.At)
	if len(r.TrafficGaps) != 1 || len(r.BandwidthRewards) != 3 {
		t.Fatalf("incomplete batch contributed evidence: %+v", r)
	}
	statuses := map[string]bool{}
	for _, v := range r.BandwidthRewards {
		statuses[v.Status] = true
		if v.RecommendedBonusPoints != 0 || v.Freshness != nil || v.SupportingEvidence != nil || v.HistoricalPeak != nil {
			t.Fatalf("unknown evidence was awarded a bonus: %+v", v)
		}
	}
	for _, status := range []string{"neutral_missing_proxy_chain", "neutral_future_evidence", "neutral_no_positive_evidence"} {
		if !statuses[status] {
			t.Fatal(statuses)
		}
	}
	// Completing a late batch makes it usable without re-stamping its sample.
	appendTraffic(t, dir, rewardPart(t, "r", 2, 1, 2, "192.0.2.10", "static.figma.com", "tcp", []string{"incomplete"}, trafficWindow(t, 31, 0, 1_000_000)))
	r = queryRewards(t, dir, Filter{Since: trafficWindow(t, 31, 0, 0).At, Until: trafficWindow(t, 32, 0, 0).At}, trafficWindow(t, 31, 0, 0).At)
	if len(r.TrafficGaps) != 0 || len(r.BandwidthRewards) != 1 || r.BandwidthRewards[0].RecommendedBonusPoints != 901 || r.BandwidthRewards[0].Freshness.EvidenceAge != "0s" {
		t.Fatalf("late batch/sample-time filter: %+v", r)
	}
}

func TestBandwidthRewardsConfiguredServiceAndMeasuredClock(t *testing.T) {
	dir := t.TempDir()
	w := trafficWindow(t, 1, 0, 20_000_000)
	// A wall clock correction cannot replace the producer's measured duration.
	w.Start = w.At.Add(time.Hour)
	w.Duration = "2s"
	appendTraffic(t, dir,
		rewardPart(t, "r", 1, 0, 2, "192.0.2.10", "static.figma.com", "tcp", []string{"DIRECT"}, w),
		rewardPart(t, "r", 1, 1, 2, "192.0.2.10", "files.figma.site", "tcp", []string{"DIRECT"}, w))
	r := queryRewards(t, dir, Filter{}, w.At)
	if len(r.BandwidthRewards) != 2 || r.BandwidthRewards[0].RecommendedBonusPoints != 10 {
		t.Fatalf("unconfigured domains combined or clock denominator changed: %+v", r.BandwidthRewards)
	}
	if err := os.WriteFile(filepath.Join(dir, "services.json"), []byte(`[{"name":"Figma","domains":["figma.com","figma.site"]}]`), 0600); err != nil {
		t.Fatal(err)
	}
	r = queryRewards(t, dir, Filter{Service: "Figma"}, w.At)
	if len(r.BandwidthRewards) != 1 {
		t.Fatal(r.BandwidthRewards)
	}
	v := r.BandwidthRewards[0]
	if v.RecommendedBonusPoints != 20 || v.ServiceMapSHA256 == "" || v.ServiceBasis != "configured_domains" || v.PositiveSourceDuration != "2s" || v.SupportingEvidence.Connections != 2 || len(v.SupportingEvidence.EventIDs) != 2 {
		t.Fatalf("mapping or measured-duration evidence: %+v", v)
	}
}

func TestBandwidthRewardsIgnoreLegacySignalsAndInconsistentBatch(t *testing.T) {
	dir := t.TempDir()
	w := trafficWindow(t, 1, 0, 1_000_000)
	appendTraffic(t, dir, rewardPart(t, "r", 1, 0, 1, "192.0.2.10", "figma.com", "tcp", []string{"exit"}, w))
	legacy, err := Parse(throughputPayload(t, "throughput_summary", "tcp", w.At), w.At, "legacy", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := withStore(dir, true, func(s *store) error { _, err := s.append([]Event{*legacy}, nil); return err }); err != nil {
		t.Fatal(err)
	}
	bad := trafficWindow(t, 31, 0, 900_000_000)
	other := bad
	other.Duration = "2s"
	appendTraffic(t, dir,
		rewardPart(t, "r", 2, 0, 2, "192.0.2.10", "figma.com", "tcp", []string{"exit"}, bad),
		rewardPart(t, "r", 2, 1, 2, "192.0.2.10", "static.figma.com", "tcp", []string{"exit"}, other))
	r := queryRewards(t, dir, Filter{}, bad.At)
	if len(r.Rows) != 1 || len(r.TrafficGaps) != 1 || len(r.BandwidthRewards) != 1 || r.BandwidthRewards[0].UndecayedBonusPoints != 1 || r.BandwidthRewards[0].ObservedSourceWindows != 1 {
		t.Fatalf("legacy or inconsistent evidence inflated bonus: %+v", r)
	}
}

func TestBandwidthRewardsStableAcrossArrivalOrderAndMihomoVersions(t *testing.T) {
	w := trafficWindow(t, 1, 0, 2_000_000)
	a := rewardPart(t, "r", 1, 0, 2, "192.0.2.11", "figma.com", "tcp", []string{"exit"}, w)
	b := rewardPart(t, "r", 1, 1, 2, "192.0.2.10", "figma.com", "tcp", []string{"exit"}, w)
	c := strings.Replace(rewardPart(t, "r", 2, 0, 1, "192.0.2.10", "figma.com", "tcp", []string{"exit"}, w), `"test-core"`, `"other-core"`, 1)
	first, second := t.TempDir(), t.TempDir()
	appendTraffic(t, first, a, b, c)
	appendTraffic(t, second, c, b, a)
	r := queryRewards(t, first, Filter{}, w.At)
	z := queryRewards(t, second, Filter{}, w.At)
	if len(r.BandwidthRewards) != 2 || !reflect.DeepEqual(r.BandwidthRewards, z.BandwidthRewards) {
		t.Fatal("arrival order changed recommendation or versions merged")
	}
	for _, v := range r.BandwidthRewards {
		if v.RecommendedBonusPoints != 2 || v.SupportingEvidence.SourceIP != "192.0.2.10" {
			t.Fatalf("tie was unstable or sources were summed: %+v", v)
		}
	}
	if _, err := Query(filepath.Join(t.TempDir(), "does-not-exist"), Filter{RewardHalfLife: -time.Second}, w.At); err == nil || !strings.Contains(err.Error(), "half-life") {
		t.Fatalf("invalid policy did not fail before storage access: %v", err)
	}
}
