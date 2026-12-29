package poolprepare

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"localclash/internal/poolcontract"
)

type sampleInventory struct {
	*inventory
	at      time.Time
	members []string
}

func (r *sampleInventory) ReadJSON(ctx context.Context, path string, v any) error {
	if path != "/providers/proxies/"+poolcontract.Automatic().Provider {
		return r.inventory.ReadJSON(ctx, path, v)
	}
	r.reads = append(r.reads, path)
	var members []map[string]string
	for _, name := range r.members {
		members = append(members, map[string]string{"name": name, "ignored": "private"})
	}
	data, _ := json.Marshal(map[string]any{"updatedAt": r.at, "proxies": members})
	return json.Unmarshal(data, v)
}

func TestAutomaticSampleReusesProductionRanking(t *testing.T) {
	now := time.Now().UTC().Add(-time.Second)
	input, inv := automaticInventory(t, now, 242)
	// Two definitions share a dialer fingerprint. Two others share one verified ID.
	input.Proxies[3]["port"] = input.Proxies[2]["port"]
	for i, v := range input.Proxies {
		name := v["name"].(string)
		v["password"] = "private"
		inv.proxies[name]["smartEndpointID"] = fmt.Sprintf("%064x", i+1)
		inv.setHealth(name, now, true, uint16(i/2+1))
		if i >= 180 && i < 196 {
			inv.proxies[name]["smartHistory"] = deliveryHistory{TCP: 3, Bytes: 1 << 20, Destinations: 2}
		}
		inv.weights = append(inv.weights, map[string]any{"Name": name, "Weight": float64(i % 2)})
	}
	inv.proxies["exit-0005"]["smartEndpointID"] = inv.proxies["exit-0004"]["smartEndpointID"]
	inv.setHealth("exit-0195", now, false, 0)
	prior := []string{"exit-0210", "exit-0211"}
	actual, err := SelectAutomatic(t.Context(), input, inv, prior, now)
	if err != nil {
		t.Fatal(err)
	}
	inv.reads = nil
	sample, err := SampleAutomatic(t.Context(), input, &sampleInventory{inv, now, actual.Names})
	if err != nil {
		t.Fatal(err)
	}
	if len(inv.reads) != 3 || len(sample.Proxies) != 242 || !sample.WeightsLoaded {
		t.Fatal(inv.reads)
	}
	data, err := json.Marshal(sample)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"exit-", "private", "example.com", "password", "server", "secret", "dialer-proxy"} {
		if strings.Contains(string(data), s) {
			t.Fatalf("unexpected sample disclosure: %s", s)
		}
	}
	var copy AutomaticSample
	if err := json.Unmarshal(data, &copy); err != nil {
		t.Fatal(err)
	}
	cases, err := copy.CompareAutomatic([]string{AutomaticNameKey(prior[0]), AutomaticNameKey(prior[1])}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got := cases[0]; got.Limit != 200 || got.Eligible != actual.Eligible || got.Eligible != 239 || len(got.Endpoints) != len(actual.Names) {
		t.Fatalf("baseline differs: eligible=%d selected=%d", got.Eligible, len(got.Endpoints))
	}
	for _, name := range actual.Names {
		if !cases[0].Endpoints[inv.proxies[name]["smartEndpointID"].(string)] {
			t.Fatal("offline ranking changed", name)
		}
	}
	if cases[0].HistorySlots != 24 || len(cases) != 15 {
		t.Fatal("expected the production 200/24 baseline and all replay controls")
	}
	seen := map[[2]int]bool{}
	found24 := false
	for _, c := range cases {
		key := [2]int{c.Limit, c.HistorySlots}
		if seen[key] || c.HistorySlots > c.Limit/6 {
			t.Fatal("duplicate or over-budget replay", key)
		}
		seen[key] = true
		found24 = found24 || c.Limit == 160 && c.HistorySlots == 24
		if c.Endpoints[fmt.Sprintf("%064x", 196)] || len(c.Endpoints) != c.Limit || c.Unmeasured < (c.Limit+9)/10 {
			t.Fatal("health, identity or exploration budget changed", c)
		}
		want := min(15, c.HistorySlots)
		if c.Reserved != want {
			t.Fatal("unused history capacity counted", c.Reserved)
		}
		if c.Limit == 200 {
			if len(c.Promoted) != 0 {
				t.Fatal("ordinary members counted as promotions")
			}
		} else if c.Proven != want || len(c.Promoted) != want {
			t.Fatal("eligible history did not lift slow exits", c.Proven, len(c.Promoted))
		}
	}
	if !found24 || !seen[[2]int{200, 10}] || !seen[[2]int{120, 20}] || !seen[[2]int{96, 16}] || !seen[[2]int{64, 10}] {
		t.Fatal("missing comparison budget")
	}
	if !slices.Equal(copy.Members, sample.Members) {
		t.Fatal("replay mutated input")
	}
}

func TestAutomaticSampleAppliesCFBeforeRanking(t *testing.T) {
	now := time.Now().UTC().Add(-time.Second)
	input, inv := automaticInventory(t, now, 205)
	for i, def := range input.Proxies {
		name := def["name"].(string)
		inv.proxies[name]["smartEndpointID"] = fmt.Sprintf("%064x", i+1)
		inv.setHealth(name, now, true, uint16(i+1))
	}
	// A second name cannot get around a verdict on the verified exit.
	id := inv.proxies["exit-0000"]["smartEndpointID"].(string)
	inv.proxies["exit-0001"]["smartEndpointID"] = id
	blocked := map[string]bool{id: true}
	actual, err := SelectAutomaticWithBlacklist(t.Context(), input, inv, nil, now, blocked)
	if err != nil || actual.Excluded != 1 || actual.Eligible != 203 {
		t.Fatalf("production eligibility: %+v %v", actual, err)
	}
	reader := &sampleInventory{inv, now, actual.Names}
	s, err := SampleAutomaticWithBlacklist(t.Context(), input, reader, blocked, now.Add(-time.Minute))
	if err != nil || !s.CFHistoryKnown || s.BoundByMembership() {
		t.Fatal("missing applicable verdicts", err)
	}
	data, err := json.Marshal(s)
	if err != nil || strings.Contains(string(data), "definition:") || strings.Contains(string(data), "exit-") {
		t.Fatal("invalid CF sample or private data", err)
	}
	var copy AutomaticSample
	if err := json.Unmarshal(data, &copy); err != nil {
		t.Fatal(err)
	}
	cases, err := copy.CompareAutomatic(nil, 0)
	if err != nil || cases[0].Eligible != actual.Eligible || len(cases[0].Endpoints) != len(actual.Names) {
		t.Fatal("CF eligibility differs", err)
	}
	for _, name := range actual.Names {
		if !cases[0].Endpoints[inv.proxies[name]["smartEndpointID"].(string)] {
			t.Fatal("published member lost", name)
		}
	}
	for _, c := range cases {
		if c.Endpoints[id] {
			t.Fatal("blocked ID readmitted")
		}
	}
	s.Proxies[0].CFExcluded = false
	if s.Validate() == nil {
		t.Fatal("accepted inconsistent verdicts for one ID")
	}
	copy.Members[0] = copy.Proxies[0].Key
	if copy.Validate() == nil {
		t.Fatal("accepted an excluded provider member")
	}
	// A verdict published after this provider round cannot change it.
	s, err = SampleAutomaticWithBlacklist(t.Context(), input, reader, blocked, now.Add(time.Millisecond))
	if err != nil || s.CFHistoryKnown || s.BoundByMembership() || s.Proxies[0].CFExcluded {
		t.Fatal("backdated verdict or inferred full pool", err)
	}
	s.Proxies[0].CFExcluded = true
	if s.Validate() == nil {
		t.Fatal("accepted exclusion without CF state")
	}
}

func TestAutomaticLegacyUnderfilledPoolBoundsCandidates(t *testing.T) {
	now := time.Now().UTC().Add(-time.Second)
	input, inv := automaticInventory(t, now, 4)
	for i, def := range input.Proxies {
		name := def["name"].(string)
		inv.proxies[name]["smartEndpointID"] = fmt.Sprintf("%064x", i+1)
		inv.setHealth(name, now, true, uint16(i+1))
	}
	inv.setHealth("exit-0003", now, false, 0)
	s, err := SampleAutomatic(t.Context(), input, &sampleInventory{inv, now, []string{"exit-0002", "exit-0003"}})
	if err != nil || !s.BoundByMembership() {
		t.Fatal("missing legacy constraint", err)
	}
	cases, err := s.CompareAutomatic(nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		if c.Eligible != 1 || !c.Endpoints[s.Proxies[2].Endpoint] {
			t.Fatalf("inferred extra eligibility or bypassed health: %+v", c)
		}
	}
}

func TestAutomaticHistoryCoverageSeparatesOverlapFromPromotions(t *testing.T) {
	at := time.Date(2026, 12, 16, 14, 0, 0, 0, time.UTC)
	s := AutomaticSample{SchemaVersion: 1, Revision: "same", ProviderAt: at, HealthAt: at, CapturedAt: at}
	// Sixteen proven exits already qualify on ordinary rank. Only the last
	// eight need help. A pool with enough space uses no reservation at all.
	for i := range 184 {
		id := fmt.Sprintf("%064x", i+1)
		p := sampledProxy{Key: AutomaticNameKey(id), Alias: i, automaticSignal: automaticSignal{
			Endpoint: id, Health: URLHistory{Alive: true, History: []DelayObservation{{Time: at, Delay: uint16(i + 1)}}},
		}}
		if i < 16 || i >= 176 {
			p.Delivery = &deliveryHistory{TCP: 3, Bytes: 3000, Destinations: 2}
		}
		s.Proxies = append(s.Proxies, p)
		s.Members = append(s.Members, p.Key)
	}
	cases, err := s.CompareAutomatic(nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		reserve, promoted := 0, 0
		if c.Limit < 184 {
			reserve = c.HistorySlots
			promoted = max(0, reserve-16)
		}
		if c.Reserved != reserve || len(c.Promoted) != promoted {
			t.Errorf("%d/%d reserved %d promoted %d", c.Limit, c.HistorySlots, c.Reserved, len(c.Promoted))
		}
		for id := range c.Promoted {
			if !c.Endpoints[id] || id < s.Proxies[176].Endpoint {
				t.Error("promoted an ordinary exit")
			}
		}
	}
}

func TestAutomaticSampleHealthCutoffAndIdentity(t *testing.T) {
	at := time.Now().UTC()
	p := sampledProxy{Key: AutomaticNameKey("n"), automaticSignal: automaticSignal{
		Endpoint: strings.Repeat("1", 64), Health: URLHistory{Alive: false, History: []DelayObservation{{Time: at.Add(-time.Minute), Delay: 40}, {Time: at, Delay: 0}}}}}
	s := AutomaticSample{SchemaVersion: 1, Revision: "input", ProviderAt: at, HealthAt: at, CapturedAt: at, Members: []string{p.Key}, Proxies: []sampledProxy{p}}
	for _, tc := range []struct {
		lag  time.Duration
		want int
	}{{time.Second, 1}, {0, 0}} {
		got, err := s.CompareAutomatic(nil, tc.lag)
		if err != nil || len(got[0].Endpoints) != tc.want {
			t.Fatalf("cutoff %s: %v %v", tc.lag, got, err)
		}
	}
	if s.Proxies[0].Health.Alive {
		t.Fatal("cutoff mutated observed health")
	}
	s.Members = append(s.Members, p.Key)
	if err := s.Validate(); err == nil {
		t.Fatal("duplicate actual member counted")
	}
	s.Members = s.Members[:1]
	s.Proxies[0].Endpoint = ""
	if err := s.Validate(); err == nil {
		t.Fatal("used name as endpoint identity")
	}
}
