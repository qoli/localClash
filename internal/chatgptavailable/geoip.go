package chatgptavailable

import (
	"net/netip"
	"slices"
	"strings"

	"localclash/internal/capability"
	"localclash/internal/geoip"
)

// Sort the complete distinct universe before probing. Unknown addresses and
// countries remain eligible, after the configured country tiers; equal ranks
// retain subscription order. The same slice later determines final admission.
func orderCandidatesByGeoIP(candidates []Candidate, path string, order []string) (*capability.GeoIPOrder, error) {
	countries, err := geoipCountries(path, candidates)
	if err != nil {
		return nil, err
	}
	ranks := make(map[string]int, len(order))
	for index, code := range order {
		ranks[code] = index
	}
	report := &capability.GeoIPOrder{Countries: slices.Clone(order), PredictedCounts: make(map[string]int)}
	rank := func(candidate Candidate) int {
		_, addr := candidateAddress(candidate)
		if value, ok := ranks[countries[addr]]; ok {
			return value
		}
		return len(order)
	}
	for _, candidate := range candidates {
		_, addr := candidateAddress(candidate)
		code := countries[addr]
		if code == "" {
			code = "unknown"
		}
		report.PredictedCounts[code]++
	}
	slices.SortStableFunc(candidates, func(a, b Candidate) int { return rank(a) - rank(b) })
	return report, nil
}

// Use only the candidate's own server. A dialer is an intermediate hop.
// Do not resolve hostnames: the resolver used by the proxy may see other IPs.
func candidateAddress(candidate Candidate) (string, netip.Addr) {
	server := strings.TrimSpace(stringValue(candidate.Proxy["server"]))
	if server == "" {
		return "unknown", netip.Addr{}
	}
	addr, err := netip.ParseAddr(server)
	if err != nil {
		return "hostname", netip.Addr{}
	}
	return "ip", addr.Unmap()
}

func countryCode(code string) bool {
	return len(code) == 2 && code[0] >= 'A' && code[0] <= 'Z' && code[1] >= 'A' && code[1] <= 'Z'
}

// geoipCountries retains the ChatGPT server-IP prediction contract; automatic
// pool geography passes separately measured egress addresses to the shared reader.
func geoipCountries(path string, candidates []Candidate) (map[netip.Addr]string, error) {
	var addresses []netip.Addr
	for _, candidate := range candidates {
		if _, address := candidateAddress(candidate); address.IsValid() {
			addresses = append(addresses, address)
		}
	}
	return geoip.Countries(path, addresses)
}
