package poolprepare

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"path/filepath"
	"slices"
	"time"

	"localclash/internal/capability"
	"localclash/internal/geoip"
	"localclash/internal/proxyprobe"
)

const autoEgressURL = "https://api64.ipify.org?format=json"

type egressObservation struct {
	IP        string
	CheckedAt time.Time
	Error     string
}

type autoGeography struct {
	Country    string
	DistanceKM float64
	Known      bool
}

type autoGeoResult struct {
	locations map[string]autoGeography
	fresh     map[string]bool
	summary   capability.AutoSamplingQuality
}

// WAN uses DIRECT; exits use their own isolated listeners. Server IPs and
// Mihomo's latency histories never substitute for observed egress addresses.
func prepareAutoGeography(ctx context.Context, proxies []map[string]any, candidates []autoCandidate, history map[string]autoObservation, opts Options) (autoGeoResult, error) {
	return preparePoolGeography(ctx, proxies, candidates, history, opts, func() error {
		return writeAutoHistory(opts.RuntimeDir, candidates, history)
	})
}

// Each pool owns its qualification history. Only the egress discovery and GEO
// calculation are shared; persistence must not write another pool's history.
func preparePoolGeography(ctx context.Context, proxies []map[string]any, candidates []autoCandidate, history map[string]autoObservation, opts Options, saveHistory func() error) (autoGeoResult, error) {
	started := time.Now()
	result := autoGeoResult{locations: make(map[string]autoGeography), fresh: make(map[string]bool)}
	if len(candidates) == 0 {
		return result, nil
	}
	database, err := geoip.Open(filepath.Join(opts.RuntimeDir, "geoip.dat"))
	if err != nil {
		return result, fmt.Errorf("read automatic pool geoip.dat: %w", err)
	}
	origin, err := probeOriginIP(ctx, proxies, opts)
	if err != nil {
		return result, fmt.Errorf("observe WAN NAT mapping through mainland STUN/DIRECT: %w", err)
	}
	originAddress := origin.Address
	originCountries, err := database.Countries([]netip.Addr{originAddress})
	if err != nil {
		return result, fmt.Errorf("locate WAN public IP: %w", err)
	}
	originCountry := originCountries[originAddress]
	if _, known := geoip.DistanceKM(originCountry, originCountry); !known {
		return result, errors.New("WAN public IP has no unambiguous GEO country representative")
	}
	result.summary.OriginCountry = originCountry
	result.summary.OriginSource = "stun_" + origin.Attribute
	result.summary.OriginEndpoint = origin.Server
	for _, attempt := range origin.Attempts {
		result.summary.OriginProbes = append(result.summary.OriginProbes, capability.OriginProbeEvidence{
			Server: attempt.Server, DurationMS: attempt.DurationMS, Error: attempt.Error,
			Selected: attempt.Selected, Canceled: attempt.Canceled,
		})
	}
	result.summary.OriginAddressFamily = "ipv4"
	if originAddress.Is6() {
		result.summary.OriginAddressFamily = "ipv6"
	}
	result.summary.GeoModel = "country_representative"
	var missing []autoCandidate
	seen := make(map[string]bool)
	for _, candidate := range candidates {
		if history[candidate.fingerprint].EgressProbedAt.IsZero() && !seen[candidate.fingerprint] {
			missing = append(missing, candidate)
			seen[candidate.fingerprint] = true
		}
	}
	for batch := range slices.Chunk(missing, proxyprobe.BatchSize) {
		names := make([]string, len(batch))
		for i, candidate := range batch {
			names[i] = candidate.name
		}
		observed, err := probeEgressBatch(ctx, proxies, names, opts)
		if err != nil {
			return result, err
		}
		for i, observation := range observed {
			candidate := batch[i]
			history[candidate.fingerprint] = history[candidate.fingerprint].afterEgress(observation)
			result.fresh[candidate.fingerprint] = true
			result.summary.EgressDiscoveryProbed++
			if observation.Error != "" {
				result.summary.EgressDiscoveryFailed++
			}
		}
	}
	if len(missing) > 0 && opts.RuntimeDir != "" {
		// IP-only records survive a later qualification failure, but cannot
		// activate warm ranking or qualify an admitted pool member.
		if err := saveHistory(); err != nil {
			return result, err
		}
	}
	var addresses []netip.Addr
	for _, candidate := range candidates {
		if address, err := netip.ParseAddr(history[candidate.fingerprint].EgressIP); err == nil {
			addresses = append(addresses, address)
		}
	}
	countries, err := database.Countries(addresses)
	if err != nil {
		return result, fmt.Errorf("locate automatic pool egresses: %w", err)
	}
	for _, candidate := range candidates {
		address, _ := netip.ParseAddr(history[candidate.fingerprint].EgressIP)
		country := countries[address]
		distance, known := geoip.DistanceKM(originCountry, country)
		result.locations[candidate.fingerprint] = autoGeography{Country: country, DistanceKM: distance, Known: known}
		if known {
			result.summary.LocatedEgresses++
		}
	}
	result.summary.GeographyDurationMS = time.Since(started).Milliseconds()
	return result, nil
}

func probeEgressBatch(ctx context.Context, proxies []map[string]any, names []string, opts Options) ([]egressObservation, error) {
	session, err := proxyprobe.Start(ctx, proxies, names, proxyprobe.Options{
		CorePath: opts.CorePath, RuntimeParent: opts.ProbeDir, RuntimePrefix: "auto-egress-probe-",
	})
	if err != nil {
		return nil, err
	}
	defer session.Close()
	observed := make([]egressObservation, len(names))
	proxyprobe.RunUntilQualified(ctx, len(names), opts.Concurrency, 0, func(ctx context.Context, index int) bool {
		client, err := session.HTTPClient(index, 5*time.Second, false)
		if err != nil {
			observed[index] = egressObservation{CheckedAt: time.Now().UTC(), Error: "client_error"}
			return false
		}
		defer client.CloseIdleConnections()
		observed[index] = measureEgressIP(ctx, client, autoEgressURL)
		return observed[index].Error == ""
	})
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return observed, session.Err()
}

func measureEgressIP(ctx context.Context, client *http.Client, endpoint string) (result egressObservation) {
	defer func() { result.CheckedAt = time.Now().UTC() }()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		result.Error = "request_error"
		return
	}
	response, err := client.Do(request)
	if err != nil {
		result.Error = probeError(err)
		return
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		result.Error = "http_status"
		return
	}
	var body struct {
		IP string `json:"ip"`
	}
	// IPv6 is at most 45 characters (270 even JSON-escaped). Bound a
	// proxy's unexpected response instead of buffering arbitrary content.
	if err := json.NewDecoder(io.LimitReader(response.Body, 512)).Decode(&body); err != nil {
		result.Error = "invalid_ip_response"
		return
	}
	address, err := netip.ParseAddr(body.IP)
	if err != nil || !address.IsGlobalUnicast() || address.IsPrivate() {
		result.Error = "invalid_public_ip"
		return
	}
	result.IP = address.Unmap().String()
	return
}
