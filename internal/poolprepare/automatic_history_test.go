package poolprepare

import (
	"fmt"
	"localclash/internal/poolcontract"
	"math"
	"slices"
	"testing"
	"time"
)

func TestAutomaticEndpointGateAndRetention(t *testing.T) {
	now := time.Now()
	in, r := automaticInventory(t, now, poolcontract.AutomaticLimit+5)
	for i, p := range in.Proxies {
		name := p["name"].(string)
		r.proxies[name]["smartEndpointID"] = fmt.Sprintf("%064x", i+1)
		r.setHealth(name, now, true, uint16(1+i))
	}
	// Preserve only the verified success. No history bypass for unhealthy,
	// malformed, newly failing or aliased entries.
	warm := deliveryHistory{TCP: 4, Bytes: 6 << 20, Destinations: 3}
	for i := 200; i < 205; i++ {
		r.proxies[fmt.Sprintf("exit-%04d", i)]["smartHistory"] = warm
	}
	r.setHealth("exit-0201", now, false, 0)
	r.proxies["exit-0202"]["smartEndpointID"] = "invalid"
	r.proxies["exit-0203"]["smartHistory"] = deliveryHistory{TCP: 3, Failures: 12, Bytes: 10 << 20}
	r.proxies["exit-0204"]["smartEndpointID"] = r.proxies["exit-0200"]["smartEndpointID"]
	got, err := SelectAutomatic(t.Context(), in, r, nil, now)
	if err != nil {
		t.Fatal(err)
	}
	if got.Eligible != 203 || len(got.Names) != 200 || !slices.Contains(got.Names, "exit-0200") || slices.Contains(got.Names, "exit-0199") {
		t.Fatalf("admission %+v", got)
	}
	for i := 201; i < 205; i++ {
		if slices.Contains(got.Names, fmt.Sprintf("exit-%04d", i)) {
			t.Fatalf("admitted %d", i)
		}
	}
}
func TestAutomaticEndpointHistoryBudgetAndExploration(t *testing.T) {
	var in []availability
	for i := 0; i < 180; i++ {
		v := availability{name: fmt.Sprintf("n%03d", i), endpoint: fmt.Sprintf("%064x", i+1), latency: float64(1 + i), success: 5, total: 5}
		if i < 150 {
			v.delivery = &deliveryHistory{UDP: 2, Bytes: 10, Destinations: 1}
			if i >= 120 {
				v.delivery = &deliveryHistory{TCP: 8, UDP: 5, Bytes: 20 << 20, Destinations: 5}
			}
		}
		in = append(in, v)
	}
	for _, limit := range []int{200, 128, 100, 64, 6, 1, 0} {
		got := automaticMembership(slices.Clone(in), limit)
		if len(got.Names) != min(len(in), limit) {
			t.Fatalf("cap %d size %d", limit, len(got.Names))
		}
		other := slices.Clone(in)
		slices.Reverse(other)
		if !slices.Equal(got.Names, automaticMembership(other, limit).Names) {
			t.Fatal("dependent on provider order")
		}
		if limit == 64 {
			var fresh, retained int
			for _, name := range got.Names {
				if name >= "n150" {
					fresh++
				} else if name >= "n120" {
					retained++
				}
			}
			if fresh != 7 || retained != 10 {
				t.Fatalf("fresh=%d protected=%d", fresh, retained)
			}
		}
	}
}
func TestAutomaticHistoryPreservesProvenOverflowWithinBudget(t *testing.T) {
	for _, tc := range []struct{ limit, protected int }{{200, 24}, {160, 24}, {120, 20}, {64, 10}} {
		// The fastest exits lack delivery samples. Slower exits have distinct
		// verified IDs and reliable first downloads. Do not reorder on output.
		var ranked []availability
		for i := range 250 {
			v := availability{name: fmt.Sprintf("n%03d", i), endpoint: fmt.Sprintf("%064x", i+1), success: 4, total: 4, latency: float64(i + 1)}
			if i >= 220 {
				v.delivery = &deliveryHistory{TCP: 4, Bytes: 8000, Destinations: 2}
			}
			ranked = append(ranked, v)
		}
		s := automaticMembership(slices.Clone(ranked), tc.limit)
		if len(s.Names) != tc.limit || !slices.IsSorted(s.Names) || s.Names[tc.limit-tc.protected] != "n220" ||
			s.Names[tc.limit-tc.protected-1] != fmt.Sprintf("n%03d", tc.limit-tc.protected-1) {
			t.Fatalf("unexpected reservation at %d: %v", tc.limit, s.Names)
		}
		// All eligible members fit. Evidence and capacity should not remove
		// a fresh candidate or manufacture a stable cohort.
		fits := automaticMembership(slices.Clone(ranked[200:]), tc.limit)
		if fits.Eligible != 50 || len(fits.Names) != 50 || fits.Names[0] != "n200" {
			t.Fatalf("under-filled pool %d: %v", tc.limit, fits.Names)
		}
	}
}

func TestAutomaticEvidenceBoundsAndMonotonicity(t *testing.T) {
	measure := func(h deliveryHistory) float64 {
		return (availability{success: 4, total: 4, delivery: &h}).retentionScore()
	}
	baseline := deliveryHistory{TCP: 3, Bytes: 3 << 20, Destinations: 2}
	for _, h := range []deliveryHistory{{TCP: 1, Bytes: 50}, {TCP: 3, Bytes: -1}, {Failures: 3}, {TCP: math.MaxUint64, Bytes: 1000}, {TCP: 2, Bytes: 30, Destinations: 65}} {
		if measure(h) != 0 {
			t.Errorf("accepted %+v", h)
		}
	}
	for _, more := range []deliveryHistory{{TCP: 4, Bytes: 3 << 20, Destinations: 2}, {TCP: 3, Bytes: 4 << 20, Destinations: 2}, {TCP: 3, Bytes: 3 << 20, Destinations: 4}} {
		if measure(more) <= measure(baseline) {
			t.Fatal("stronger evidence lost")
		}
	}
	worse := baseline
	worse.Failures++
	if measure(worse) >= measure(baseline) {
		t.Fatal("failure did not reduce retention")
	}
}

func TestCFBlacklistPrecedesAutomaticCapAndFollowsEndpoint(t *testing.T) {
	now := time.Now()
	in, r := automaticInventory(t, now, poolcontract.AutomaticLimit+2)
	id := fmt.Sprintf("%064x", 123)
	for i, p := range in.Proxies {
		name := p["name"].(string)
		r.setHealth(name, now, true, uint16(i+1))
		if i < 2 {
			r.proxies[name]["smartEndpointID"] = id
			r.proxies[name]["smartHistory"] = deliveryHistory{TCP: 5, Bytes: 5000, Destinations: 2}
		}
	}
	s, err := SelectAutomaticWithBlacklist(t.Context(), in, r, nil, now, map[string]bool{id: true})
	if err != nil || s.Excluded != 1 || len(s.Names) != 200 || len(s.Probes) != 201 || !s.Inventory[id] || s.Names[0] != "exit-0002" || s.Names[199] != "exit-0201" {
		t.Fatal(err, s.Names)
	}
	if last := s.Probes[200]; last.ID != id || last.DeliveryScore <= 0 {
		t.Fatal("no recovery probe", last)
	}
	fallback := s.Probes[0].ID
	if fallback == "" || fallback == "exit-0002" {
		t.Fatal(fallback)
	}
	// A replacement using the same display name must not inherit the ban.
	r.proxies["exit-0000"]["smartEndpointID"] = fmt.Sprintf("%064x", 456)
	s, err = SelectAutomaticWithBlacklist(t.Context(), in, r, nil, now, map[string]bool{id: true, fallback: true})
	if err != nil || s.Excluded != 2 || s.Names[0] != "exit-0000" || s.Names[1] != "exit-0003" {
		t.Fatal(err, s.Names)
	}
}
