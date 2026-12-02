package chatgptavailable

import (
	"context"
	"encoding/json"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
)

func TestGeoOrderingRetainsUnknownAndOtherCountriesAndSubscriptionOrder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "geoip.dat")
	data := append(testGeoEntry("US", "192.0.2.0/24", false), testGeoEntry("RU", "198.51.100.0/24", false)...)
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	proxies := []map[string]any{
		{"name": "hostname", "server": "private.invalid"}, {"name": "other", "server": "198.51.100.1"},
		{"name": "preferred-a", "server": "192.0.2.1"}, {"name": "unknown-ip", "server": "203.0.113.1"},
		{"name": "preferred-b", "server": "192.0.2.2"},
	}
	probe := proberFunc(func(_ context.Context, candidates []Candidate, _ int) ([]Observation, error) {
		var names []string
		var observed []Observation
		for _, candidate := range candidates {
			names = append(names, candidate.Name)
			observed = append(observed, Observation{Fingerprint: candidate.Fingerprint, Available: true, StatsigCountry: "TW"})
		}
		if !slices.Equal(names, []string{"preferred-a", "preferred-b", "hostname", "other", "unknown-ip"}) {
			t.Fatalf("unknown exits were dropped or equal-rank stability changed: %v", names)
		}
		return observed, nil
	})
	result, err := Rebuild(t.Context(), proxies, probe, Options{SnapshotPath: filepath.Join(t.TempDir(), "snapshot.json"), GeoIPPath: path, CountryOrder: []string{"US"}, QualifiedLimit: 50})
	if err != nil || result.QualifiedCount != 5 || result.StatsigCountries["preferred-a"] != "TW" || proxies[0]["name"] != "hostname" {
		t.Fatalf("ordering changed qualification, measured country or source: %+v, %v", result, err)
	}
}

func TestGeoOrderingFailureDoesNotProbeOrReplaceSnapshot(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "geoip.dat")
	snapshot := filepath.Join(dir, "snapshot.json")
	previous := []byte("previous publication")
	if err := os.WriteFile(snapshot, previous, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte{0xff}, 0600); err != nil {
		t.Fatal(err)
	}
	probe := proberFunc(func(context.Context, []Candidate, int) ([]Observation, error) {
		t.Fatal("failed ordering silently ran an unordered probe")
		return nil, nil
	})
	_, err := Rebuild(t.Context(), []map[string]any{{"name": "exit", "server": "192.0.2.1"}}, probe,
		Options{SnapshotPath: snapshot, GeoIPPath: path, CountryOrder: []string{"US"}, QualifiedLimit: 50})
	if err == nil || !strings.Contains(err.Error(), "order ChatGPT candidates by GeoIP") {
		t.Fatalf("missing ordering error: %v", err)
	}
	got, readErr := os.ReadFile(snapshot)
	if readErr != nil || !slices.Equal(got, previous) {
		t.Fatalf("failed ordering replaced the previous snapshot: %q, %v", got, readErr)
	}
}

func testGeoEntry(code, prefix string, inverse bool) []byte {
	p := netip.MustParsePrefix(prefix)
	cidr := protowire.AppendBytes(protowire.AppendTag(nil, 1, protowire.BytesType), p.Addr().AsSlice())
	cidr = protowire.AppendVarint(protowire.AppendTag(cidr, 2, protowire.VarintType), uint64(p.Bits()))
	// Place country and reverse flag after the CIDR to exercise arbitrary field order.
	entry := protowire.AppendBytes(protowire.AppendTag(nil, 2, protowire.BytesType), cidr)
	entry = protowire.AppendString(protowire.AppendTag(entry, 1, protowire.BytesType), code)
	if inverse {
		entry = protowire.AppendVarint(protowire.AppendTag(entry, 3, protowire.VarintType), 1)
	}
	return protowire.AppendBytes(protowire.AppendTag(nil, 1, protowire.BytesType), entry)
}

func TestGeoIPShadowUsesFinalLiteralWithoutChangingMeasuredCountry(t *testing.T) {
	var data []byte
	for _, e := range [][]byte{
		testGeoEntry("ru", "192.0.2.0/24", false), testGeoEntry("SE", "192.0.2.128/25", false),
		testGeoEntry("SE", "2001:db8::/32", false), testGeoEntry("TEST", "192.0.2.0/24", false),
		testGeoEntry("US", "192.0.2.0/24", true),
	} {
		data = append(data, e...)
	}
	candidates := []Candidate{
		{Proxy: map[string]any{"server": "192.0.2.1", "dialer-proxy": "private-dialer"}},
		{Proxy: map[string]any{"server": "192.0.2.128"}},
		{Proxy: map[string]any{"server": "2001:db8::1"}},
		{Proxy: map[string]any{"server": "private-host.invalid"}},
		{}, {Proxy: map[string]any{"server": "198.51.100.1"}},
	}
	path := filepath.Join(t.TempDir(), "geoip.dat")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	countries, err := geoipCountries(path, candidates)
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []struct{ kind, code, prediction string }{
		{"ip", "RU", "unsupported"}, {"ip", "", "unknown"}, {"ip", "SE", "supported"},
		{"hostname", "", "unknown"}, {"unknown", "", "unknown"}, {"ip", "", "unknown"},
	} {
		ev := candidateTiming(candidates[i], countries, Observation{Available: true, StatsigCountry: "SE"})
		if ev.AddressKind != want.kind || ev.PredictedCountry != want.code || ev.GeoIPPrediction != want.prediction ||
			ev.Chained != (i == 0) || ev.StatsigCountry != "SE" || ev.Outcome != "qualified" {
			t.Errorf("candidate %d: %+v", i, ev)
		}
		raw, err := json.Marshal(ev)
		if err != nil || strings.Contains(string(raw), "private-") || strings.Contains(string(raw), "192.0.2.") {
			t.Fatalf("shadow event contains a raw identifier: %v", err)
		}
	}
	// A damaged update must discard any partial matches.
	if err := os.WriteFile(path, append(data, 0xff), 0600); err != nil {
		t.Fatal(err)
	}
	if partial, err := geoipCountries(path, candidates); err == nil || partial != nil {
		t.Fatalf("invalid database returned %v, %v", partial, err)
	}
}
