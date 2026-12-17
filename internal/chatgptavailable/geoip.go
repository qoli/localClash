package chatgptavailable

import (
	"net/netip"
	"slices"
	"strings"

	"localclash/internal/capability"
	"localclash/internal/geoip"
)

// Sort the complete distinct universe before probing. Subscription country
// labels describe intended exits, including hostnames and relayed servers;
// server GeoIP is an ordering hint for unlabeled exits. Unknown countries stay
// eligible after the configured tiers. Equal ranks retain subscription order.
func orderCandidatesByGeoIP(candidates []Candidate, path string, order []string) (*capability.GeoIPOrder, error) {
	countries, err := ServerCountries(path, candidates)
	if err != nil {
		return nil, err
	}
	report := &capability.GeoIPOrder{Countries: slices.Clone(order), PredictedCounts: make(map[string]int), NameHintCounts: make(map[string]int)}
	ranks := make(map[string]int, len(candidates))
	for _, candidate := range candidates {
		code := countries[candidate.Fingerprint]
		if code == "" {
			code = "unknown"
		}
		report.PredictedCounts[code]++
		if hint := countryNameHint(candidate.Name); hint != "" {
			report.NameHintCounts[hint]++
			code = hint
		}
		ranks[candidate.Fingerprint] = countryRank(order, code)
	}
	slices.SortStableFunc(candidates, func(a, b Candidate) int { return ranks[a.Fingerprint] - ranks[b.Fingerprint] })
	return report, nil
}

// OrderCandidates exposes offline geography hints to the common pool protocol.
// It performs no connectivity test and supplies no qualification verdict.
func OrderCandidates(candidates []Candidate, path string, order []string) (*capability.GeoIPOrder, error) {
	return orderCandidatesByGeoIP(candidates, path, order)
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

// ServerCountries maps exit fingerprints to server GeoIP only. Never infer
// a fallback country from a subscription label or an intermediate dialer.
func ServerCountries(path string, candidates []Candidate) (map[string]string, error) {
	countries, err := geoipCountries(path, candidates)
	if err != nil {
		return nil, err
	}
	result := make(map[string]string, len(candidates))
	for _, candidate := range candidates {
		_, addr := candidateAddress(candidate)
		result[candidate.Fingerprint] = countries[addr]
	}
	return result, nil
}
