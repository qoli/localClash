package chatgptavailable

import "testing"

func TestCountryNameHintsRecognizeSubscriptionLabelsWithoutInventingAmbiguousCountries(t *testing.T) {
	for _, tc := range []struct{ name, want string }{
		{"[02] 🇹🇼 台湾01", "TW"}, {"[01] 🇨🇳台湾01 | TW", "TW"},
		{"台灣02", "TW"}, {"Taiwan 03", "TW"}, {"[03] tw-04", ""},
		{"🇺🇸 美國01", "US"}, {"美国02", "US"}, {"United States 03", "US"},
		{"🇯🇵 日本01", "JP"}, {"Japan 02", "JP"}, {"jp-03", ""},
		{"🇸🇬 新加坡01", "SG"}, {"獅城02", ""}, {"Singapore 03", "SG"},
		{"US01IEPL", "US"}, {"US_01", "US"}, {"us01", ""},
		{"SFO 01", "US"}, {"洛杉矶 02", "US"}, {"🇼🇸 01", "TW"},
		{"NRT 01", "JP"}, {"SIN 01", "SG"}, {"TPE 01", "TW"},
		{"香港 Plus", ""}, {"日本 PLUS", "JP"}, {"新加坡 plus", "SG"},
		{"ASUS", ""}, {"AUS-01", ""}, {"USWest", ""},
		{"business", ""}, {"process", ""}, {"relax", ""},
		{"尼日利亚", ""}, {"印尼日惹", ""}, {"-日常", ""},
		{"日01", "JP"}, {"-日本01", "JP"},
		{"TW US ambiguous", ""}, {"🇺🇸 台灣", ""}, {"network", ""},
		{"AUSTIN", ""}, {"XSGY", ""}, {"ordinary hostname exit", ""},
	} {
		if got := countryNameHint(tc.name); got != tc.want {
			t.Errorf("name %q: hint=%q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestMeasuredCountryOrderingDoesNotUseNameOrServer(t *testing.T) {
	for _, order := range [][]string{{"TW", "US"}, {"US", "TW"}} {
		candidates := []Candidate{{Name: "US label", Fingerprint: "one"}, {Name: "TW label", Fingerprint: "two"}, {Name: "TW without country", Fingerprint: "unknown"}}
		observed := map[string]Observation{"one": {StatsigCountry: "TW"}, "two": {StatsigCountry: "US"}}
		orderCandidatesByObservedCountry(candidates, observed, order)
		want := "US label"
		if order[0] == "US" {
			want = "TW label"
		}
		if candidates[0].Name != want || candidates[2].Fingerprint != "unknown" {
			t.Fatalf("name replaced measured country: %+v", candidates)
		}
	}
}
