package smartobserve

import (
	"encoding/json"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"

	"localclash/internal/smartexternal"
)

func scopedRewardPart(t *testing.T, batch, index, count uint64, source, host, network, config string, windows ...TrafficWindow) string {
	t.Helper()
	wire := rewardPart(t, "runtime", batch, index, count, source, host, network, []string{"exit", "smart", "app"}, windows...)
	var e Event
	if err := json.Unmarshal([]byte(strings.TrimPrefix(wire, TrafficPrefix)), &e); err != nil {
		t.Fatal(err)
	}
	e.Traffic.ConfigurationID = config
	e.AddressFamily = "ipv4"
	data, _ := json.Marshal(e)
	return TrafficPrefix + string(data)
}
func rewardIdentity() smartexternal.Identity {
	return smartexternal.Identity{RuntimeID: "runtime", ConfigurationID: "config", CoreVersion: "smart-test"}
}
func findAdvice(t *testing.T, result AdviceResult, source, host string) AdviceRow {
	t.Helper()
	for _, row := range result.Rows {
		if row.SourceIP == source && reflect.DeepEqual(row.Hosts, []string{host}) {
			return row
		}
	}
	t.Fatalf("missing advice %s/%s: %+v", source, host, result)
	return AdviceRow{}
}
func TestExternalRewardsAlignedSustainedSourceIsolationAndExpiry(t *testing.T) {
	dir := t.TempDir()
	var a, b []TrafficWindow
	for seq := uint64(1); seq <= 10; seq++ {
		a = append(a, trafficWindow(t, seq, 0, 8_000_000))
		b = append(b, trafficWindow(t, seq, 0, 12_000_000))
	}
	appendTraffic(t, dir,
		scopedRewardPart(t, 1, 0, 3, "192.0.2.10", "www.figma.com", "tcp", "config", a...),
		scopedRewardPart(t, 1, 1, 3, "192.0.2.10", "static.figma.com", "tcp", "config", b...),
		scopedRewardPart(t, 1, 2, 3, "192.0.2.11", "www.figma.com", "tcp", "config", trafficWindow(t, 10, 0, 100_000_000)))
	engine := new(AdviceEngine)
	now := a[9].At
	result, err := engine.Update(dir, now)
	if err != nil {
		t.Fatal(err)
	}
	r := findAdvice(t, result, "192.0.2.10", "www.figma.com")
	if r.Points != 40 || r.BurstRate != 20 || r.SustainedRate == nil || *r.SustainedRate != 20 || !r.EvidenceStart.Equal(a[0].Start) || len(r.EventIDs) != 2 || result.Applied || !result.AdvisoryOnly {
		t.Fatalf("formula or evidence: %+v", r)
	}
	other := findAdvice(t, result, "192.0.2.11", "www.figma.com")
	if other.Points != 100 || other.SustainedRate != nil {
		t.Fatalf("cross-device reward or fabricated ten-window proof: %+v", other)
	}
	result, err = engine.Update(dir, now.Add(20*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if result.LoadedBatches != 0 || findAdvice(t, result, "192.0.2.10", "www.figma.com").Points != 20 {
		t.Fatalf("did not decay without new records: %+v", result)
	}
	result, err = engine.Update(dir, now.Add(33*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Rows) != 0 {
		t.Fatalf("expired reward survived: %+v", result.Rows)
	}
}
func TestExternalRewardsPartialLateBatchConfigurationAndZeroNeverRefresh(t *testing.T) {
	dir := t.TempDir()
	w := trafficWindow(t, 1, 0, 20_000_000)
	appendTraffic(t, dir, scopedRewardPart(t, 1, 0, 2, "192.0.2.10", "www.figma.com", "tcp", "config", w))
	engine := new(AdviceEngine)
	r, err := engine.Update(dir, w.At)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Rows) != 0 || len(r.TrafficGaps) != 1 {
		t.Fatalf("incomplete batch earned points: %+v", r)
	}
	appendTraffic(t, dir, scopedRewardPart(t, 1, 1, 2, "192.0.2.10", "static.figma.com", "tcp", "config", trafficWindow(t, 1, 0, 10_000_000)))
	r, err = engine.Update(dir, w.At.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if r.LoadedBatches != 1 || math.Abs(findAdvice(t, r, "192.0.2.10", "www.figma.com").RawPoints-30) > 1e-9 {
		t.Fatalf("late part not incrementally reconsidered: %+v", r)
	}
	zero := trafficWindow(t, 2, 0, 0)
	appendTraffic(t, dir, scopedRewardPart(t, 2, 0, 1, "192.0.2.10", "www.figma.com", "tcp", "config", zero))
	r, err = engine.Update(dir, w.At.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	got := findAdvice(t, r, "192.0.2.10", "www.figma.com")
	if !got.EvidenceAt.Equal(w.At) || !got.ExpiresAt.Equal(w.At.Add(33*time.Minute)) {
		t.Fatalf("idle refreshed old proof: %+v", got)
	}
	identity := smartexternal.Identity{RuntimeID: "runtime", ConfigurationID: "new-config", CoreVersion: got.CoreVersion}
	if len(r.Snapshot(identity, 0).Entries) != 0 {
		t.Fatal("old configuration reward transferred")
	}
}
func TestExternalRewardsRevocationNeedsWhollyNewProofAndExactScope(t *testing.T) {
	dir := t.TempDir()
	var windows []TrafficWindow
	for seq := uint64(1); seq <= 10; seq++ {
		windows = append(windows, trafficWindow(t, seq, 0, 20_000_000))
	}
	appendTraffic(t, dir, scopedRewardPart(t, 1, 0, 1, "192.0.2.10", "www.figma.com", "tcp", "config", windows...))
	now := windows[9].At
	engine := new(AdviceEngine)
	r, err := engine.Update(dir, now)
	if err != nil {
		t.Fatal(err)
	}
	row := r.Rows[0]
	identity := row.Identity
	revoked := smartexternal.Revocation{SourceIP: row.SourceIP, AddressFamily: "ipv4", Destination: "www.figma.com", Network: "tcp", Group: "smart", Node: "exit", At: now.Add(time.Nanosecond), Until: now.Add(5 * time.Minute), Reason: "confirmed"}
	state := smartexternal.Status{Identity: identity, Revocations: []smartexternal.Revocation{revoked}}
	r, err = engine.UpdateForController(dir, now.Add(time.Second), state)
	if err != nil {
		t.Fatal(err)
	}
	if r.Rows[0].Points != 0 || r.Rows[0].Eligibility != "awaiting_revalidation" {
		t.Fatalf("revocation ineffective: %+v", r.Rows)
	}
	// A late reply ends the hold but does not resurrect the old peak.
	state.Revocations[0].Until = now.Add(time.Second)
	r, err = engine.UpdateForController(dir, now.Add(2*time.Second), state)
	if err != nil {
		t.Fatal(err)
	}
	if r.Rows[0].Points != 0 {
		t.Fatal("late reply restored old high score")
	}
	// The first fresh small window cannot reuse nine high windows before failure.
	fresh := trafficWindow(t, 12, 0, 1_000_000)
	appendTraffic(t, dir, scopedRewardPart(t, 2, 0, 1, row.SourceIP, "www.figma.com", "tcp", "config", fresh))
	r, err = engine.UpdateForController(dir, fresh.At, state)
	if err != nil {
		t.Fatal(err)
	}
	got := r.Rows[0]
	if got.Points != 1 || got.SustainedRate != nil || !got.EvidenceAt.Equal(fresh.At) {
		t.Fatalf("recovery reused old proof: %+v", got)
	}
	// An IPv6 or UDP failure cannot revoke this IPv4 TCP proof.
	state.Revocations[0].AddressFamily = "ipv6"
	r, err = engine.UpdateForController(dir, fresh.At, state)
	if err != nil {
		t.Fatal(err)
	}
	if r.Rows[0].Points <= 1 {
		t.Fatal("another address family withdrew a TCP reward")
	}
}
func TestExternalRewardsDurableWithdrawalOrder(t *testing.T) {
	dir := t.TempDir()
	w := trafficWindow(t, 1, 0, 20_000_000)
	appendTraffic(t, dir, scopedRewardPart(t, 1, 0, 1, "192.0.2.10", "www.figma.com", "tcp", "config", w))
	r, err := new(AdviceEngine).Update(dir, w.At)
	if err != nil {
		t.Fatal(err)
	}
	id := r.Rows[0].Identity
	rev := smartexternal.Revocation{SourceIP: "192.0.2.10", AddressFamily: "ipv4", Destination: "www.figma.com", Network: "tcp", Group: "smart", Node: "exit", FlowID: "flow", At: w.At.Add(time.Second), Until: w.At.Add(5 * time.Minute)}
	makeEvent := func(kind string, at time.Time, r smartexternal.Revocation) Event {
		wire := map[string]any{"schema_version": 1, "event": kind, "at": at, "applied": false, "runtime_id": id.RuntimeID, "configuration_id": id.ConfigurationID, "core_version": id.CoreVersion, "revocation": r}
		raw, _ := json.Marshal(wire)
		e, err := Parse(ExternalRewardPrefix+string(raw), at, "test", "")
		if err != nil {
			t.Fatal(err)
		}
		return *e
	}
	withdrawal := makeEvent("external_reward_revoked", rev.At, rev)
	released := rev
	released.Until = rev.At.Add(time.Second)
	release := makeEvent("external_reward_revalidated", released.Until, released)
	if err := withStore(dir, true, func(s *store) error { _, err := s.append([]Event{release, withdrawal}, nil); return err }); err != nil {
		t.Fatal(err)
	}
	if err := withStore(dir, false, func(s *store) error {
		values, err := s.rewardRevocations(release.At)
		if err != nil {
			return err
		}
		if len(values[id]) != 1 || !values[id][0].Until.Equal(released.Until) {
			t.Fatalf("late withdrawal overrode newer release: %+v", values)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	r, err = new(AdviceEngine).Update(dir, release.At)
	if err != nil {
		t.Fatal(err)
	}
	if r.Rows[0].Points != 0 {
		t.Fatal("durable old proof resurrected")
	}
	legacy, err := Query(dir, Filter{IncludeEvents: true}, release.At)
	if err != nil {
		t.Fatal(err)
	}
	if len(legacy.Rows) != 0 {
		t.Fatal("external observations became UDP lifecycle summaries")
	}
}
func TestExternalRewardsUnknownIdentityAndFutureNeverPublish(t *testing.T) {
	dir := t.TempDir()
	w := trafficWindow(t, 1, 0, 20_000_000)
	appendTraffic(t, dir, scopedRewardPart(t, 1, 0, 1, "192.0.2.10", "www.figma.com", "tcp", "", w))
	r, err := new(AdviceEngine).Update(dir, w.At)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Rows) != 1 || r.Rows[0].Points != 0 || r.Rows[0].Eligibility != "scope_unknown" {
		t.Fatalf("unproven identity rewarded: %+v", r)
	}
	r, err = new(AdviceEngine).Update(dir, w.At.Add(-time.Nanosecond))
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Rows) != 0 {
		t.Fatal("future proof rewarded")
	}
}

func TestExternalRewardsMixedConfigurationBatchAndBurstRecovery(t *testing.T) {
	dir := t.TempDir()
	var old []TrafficWindow
	for seq := uint64(1); seq <= 10; seq++ {
		old = append(old, trafficWindow(t, seq, 0, 20_000_000))
	}
	appendTraffic(t, dir,
		scopedRewardPart(t, 1, 0, 2, "192.0.2.10", "www.figma.com", "tcp", "config", old...),
		scopedRewardPart(t, 1, 1, 2, "192.0.2.10", "www.figma.com", "tcp", "new-config", trafficWindow(t, 10, 0, 2_000_000)))
	engine := new(AdviceEngine)
	now := old[9].At
	r, err := engine.Update(dir, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.TrafficGaps) != 0 || len(r.Rows) != 2 {
		t.Fatalf("configuration change made a valid batch incomplete: %+v", r)
	}
	var identity smartexternal.Identity
	for _, v := range r.Rows {
		if v.ConfigurationID == "config" {
			identity = v.Identity
		}
	}
	// A fresh window begins exactly at failure, but its ten-window history does
	// not. Only its own burst can revalidate, not the old sustained component.
	rev := smartexternal.Revocation{SourceIP: "192.0.2.10", AddressFamily: "ipv4", Destination: "www.figma.com", Network: "tcp", Group: "smart", Node: "exit", At: now, Until: now}
	fresh := trafficWindow(t, 11, 0, 1_000_000)
	appendTraffic(t, dir, scopedRewardPart(t, 2, 0, 1, "192.0.2.10", "www.figma.com", "tcp", "config", fresh))
	r, err = engine.UpdateForController(dir, fresh.At, smartexternal.Status{Identity: identity, Revocations: []smartexternal.Revocation{rev}})
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range r.Rows {
		if v.ConfigurationID == "config" && (v.Points != 1 || v.SustainedRate != nil || !v.EvidenceStart.Equal(fresh.Start)) {
			t.Fatalf("old nine windows re-earned a sustained reward: %+v", v)
		}
	}
}

func TestExternalRewardsRemoteDNSFamilyIsAnExactUnknownScope(t *testing.T) {
	dir := t.TempDir()
	w := trafficWindow(t, 1, 0, 20_000_000)
	wire := scopedRewardPart(t, 1, 0, 1, "192.0.2.10", "release-assets.githubusercontent.com", "tcp", "config", w)
	var event Event
	if err := json.Unmarshal([]byte(strings.TrimPrefix(wire, TrafficPrefix)), &event); err != nil {
		t.Fatal(err)
	}
	event.AddressFamily = "unknown"
	raw, _ := json.Marshal(event)
	appendTraffic(t, dir, TrafficPrefix+string(raw))
	result, err := new(AdviceEngine).Update(dir, w.At)
	if err != nil {
		t.Fatal(err)
	}
	row := result.Rows[0]
	if row.Eligibility != "eligible" || row.Points != 20 || row.AddressFamily != "unknown" || !reflect.DeepEqual(row.Missing, []string{"destination_address_family"}) {
		t.Fatalf("remote-resolved delivery was lost or falsely marked IPv4: %+v", row)
	}
	rev := smartexternal.Revocation{SourceIP: row.SourceIP, AddressFamily: "ipv4", Destination: row.Hosts[0], Network: row.Network, Group: "smart", Node: "exit", At: w.At, Until: w.At.Add(time.Minute)}
	if smartexternal.Invalidated(row.Entry, rev, w.At) {
		t.Fatal("known IPv4 failure contaminated unknown remote scope")
	}
}
