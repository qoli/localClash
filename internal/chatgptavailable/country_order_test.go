package chatgptavailable

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestCountryNameHintsRecognizeSubscriptionLabelsWithoutInventingAmbiguousCountries(t *testing.T) {
	for _, tc := range []struct{ name, want string }{
		{"[02] 🇹🇼 台湾01", "TW"}, {"[01] 🇨🇳台湾01 | TW", "TW"},
		{"台灣02", "TW"}, {"Taiwan 03", "TW"}, {"[03] tw-04", "TW"},
		{"🇺🇸 美國01", "US"}, {"美国02", "US"}, {"United States 03", "US"},
		{"🇯🇵 日本01", "JP"}, {"Japan 02", "JP"}, {"jp-03", "JP"},
		{"🇸🇬 新加坡01", "SG"}, {"獅城02", "SG"}, {"Singapore 03", "SG"},
		{"TW US ambiguous", ""}, {"🇺🇸 台灣", ""}, {"network", ""},
		{"AUSTIN", ""}, {"XSGY", ""}, {"ordinary hostname exit", ""},
	} {
		if got := countryNameHint(tc.name); got != tc.want {
			t.Errorf("name %q: hint=%q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestCountryAdmissionUsesMeasuredCountryRatherThanNameOrServer(t *testing.T) {
	path := filepath.Join(t.TempDir(), "geoip.dat")
	if err := os.WriteFile(path, testGeoEntry("US", "192.0.2.0/24", false), 0600); err != nil {
		t.Fatal(err)
	}
	proxies := []map[string]any{
		{"name": "US label", "server": "192.0.2.1"},
		{"name": "TW label", "server": "192.0.2.2"},
		{"name": "TW without country", "server": "192.0.2.3"},
		{"name": "TW rejected", "server": "192.0.2.4"},
	}
	probe := proberFunc(func(_ context.Context, candidates []Candidate, _ int) ([]Observation, error) {
		var observed []Observation
		for _, c := range candidates {
			country := map[string]string{"US label": "TW", "TW label": "US", "TW rejected": "TW"}[c.Name]
			observed = append(observed, Observation{Fingerprint: c.Fingerprint, Available: c.Name != "TW rejected", StatsigCountry: country})
		}
		return observed, nil
	})
	for _, tc := range []struct {
		order []string
		want  []string
	}{
		{[]string{"TW", "US"}, []string{"US label", "TW label", "TW without country"}},
		{[]string{"US", "TW"}, []string{"TW label", "US label", "TW without country"}},
	} {
		result, err := Rebuild(t.Context(), proxies, probe, Options{SnapshotPath: filepath.Join(t.TempDir(), "snapshot.json"), GeoIPPath: path, CountryOrder: tc.order, QualifiedLimit: 2})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(result.Qualified, tc.want) || result.StatsigCountries["TW without country"] != "" {
			t.Fatalf("name or entry IP overrode fresh measured geography: members=%v countries=%v", result.Qualified, result.StatsigCountries)
		}
	}
}
