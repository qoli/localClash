package chatgptavailable

import (
	"regexp"
	"slices"
)

var countryNameHints = []struct {
	country string
	pattern *regexp.Regexp
}{
	{"US", regexp.MustCompile(`(?i)(🇺🇸|美国|美國|(^|[^A-Za-z])US([^A-Za-z]|$)|United.?States|America)`)},
	{"TW", regexp.MustCompile(`(?i)(🇹🇼|台湾|台灣|(^|[^A-Za-z])TW([^A-Za-z]|$)|Taiwan)`)},
	{"JP", regexp.MustCompile(`(?i)(🇯🇵|日本|(^|[^A-Za-z])JP([^A-Za-z]|$)|Japan)`)},
	{"SG", regexp.MustCompile(`(?i)(🇸🇬|新加坡|狮城|獅城|(^|[^A-Za-z])SG([^A-Za-z]|$)|Singapore)`)},
}

// Names are subscription hints for probe order, never measured geography or
// qualification. Conflicting country labels do not identify an exit country.
func countryNameHint(name string) string {
	var country string
	for _, hint := range countryNameHints {
		if hint.pattern.MatchString(name) {
			if country != "" {
				return ""
			}
			country = hint.country
		}
	}
	return country
}

func countryRank(order []string, country string) int {
	if index := slices.Index(order, country); index >= 0 {
		return index
	}
	return len(order)
}

// Once probed, admission follows fresh Statsig geography. Neither a name hint
// nor an entry server's GeoIP may override the measured exit or fill in a
// missing country. Equal ranks preserve the original probe order.
func orderCandidatesByObservedCountry(candidates []Candidate, observed map[string]Observation, order []string) {
	if len(order) == 0 {
		return
	}
	slices.SortStableFunc(candidates, func(a, b Candidate) int {
		return countryRank(order, observed[a.Fingerprint].StatsigCountry) - countryRank(order, observed[b.Fingerprint].StatsigCountry)
	})
}
