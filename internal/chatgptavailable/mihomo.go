package chatgptavailable

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/andybalholm/brotli"
	"localclash/internal/proxyprobe"
)

const (
	oauthTokenURL = "https://auth.openai.com/oauth/token"
	// OAuth client IDs are public application identifiers, not OpenAI account credentials.
	oauthClientID           = "app_WXrF1LSkiTtfYqiL6XtjygvX"
	dummyRefreshToken       = "localclash-dummy-refresh-token"
	oauthRegionSupported    = "region_supported"
	oauthRegionUnsupported  = "unsupported_country_region_territory"
	oauthUnexpectedResponse = "unexpected_response"
	oauthTransportFailure   = "transport_failure"

	statsigInitializeURL = "https://ab.chatgpt.com/v1/initialize"
	// Statsig client SDK keys are public application identifiers, not OpenAI account credentials.
	statsigClientKey = "client-zUdXdSTygXJdzoE0sWTkP8GKTVsUMF2IRM7ShVO2JAG"
	// The observed response is about 0.4 MiB compressed and just over 4 MiB
	// decoded. Leave at least 2 MiB of growth room in each stream. Reaching a
	// limit leaves the country unverified for enhanced filtering.
	statsigMaxCompressedBytes   = 4 * 1024 * 1024
	statsigMaxDecompressedBytes = 8 * 1024 * 1024
	statsigReachable            = "reachable"
	statsigRejected             = "rejected"
	statsigUnsupportedCountry   = "unsupported_country"
	statsigReadLimitExceeded    = "read_limit_exceeded"
	statsigUnexpectedResponse   = "unexpected_response"
	statsigTransportFailure     = "transport_failure"
)

type MihomoOptions struct {
	CorePath             string
	RuntimeParent        string
	GeoIPPath            string // Optional local database for probe timing diagnostics.
	Definitions          []map[string]any
	Concurrency          int
	Attempts             int
	RequestTimeout       time.Duration
	RetryDelay           time.Duration // Minimum spacing between the starts of consecutive attempts.
	OAuthEndpoint        string
	OAuthClientID        string
	StatsigEndpoint      string
	StatsigClientKey     string
	DNSOverHTTPSEndpoint string
	EnhancedFilter       bool
	Round                *ProbeRound
}

type MihomoProber struct {
	options      MihomoOptions
	timings      *probeTimings
	probeOAuth   func(context.Context, *http.Client, string, string, time.Duration) oauthProbeResult
	probeStatsig func(context.Context, *http.Client, string, string, time.Duration) statsigProbeResult
	probeIPPaths func(context.Context, *http.Client) IPVerification
	probeStreams func(context.Context, *http.Client) *streamVerification
	streamSlots  chan struct{}
	batchProbe   func(context.Context, []Candidate, int, int, map[netip.Addr]string, map[string]Observation) ([]Observation, error)
}

func RebuildWithMihomo(ctx context.Context, proxies []map[string]any, corePath, runtimeParent, snapshotPath string) (Result, error) {
	return RebuildCandidateWithMihomo(ctx, proxies, corePath, runtimeParent, snapshotPath, snapshotPath)
}

func RebuildCandidateWithMihomo(ctx context.Context, proxies []map[string]any, corePath, runtimeParent, snapshotPath, previousSnapshotPath string) (Result, error) {
	eligible, err := SelectableProxyNames(proxies)
	if err != nil {
		return Result{}, err
	}
	return RebuildSelectedCandidateWithMihomo(ctx, proxies, eligible, corePath, runtimeParent, snapshotPath, previousSnapshotPath)
}

func RebuildSelectedCandidateWithMihomo(ctx context.Context, proxies []map[string]any, eligible []string, corePath, runtimeParent, snapshotPath, previousSnapshotPath string) (Result, error) {
	prober, err := NewMihomoProber(MihomoOptions{
		CorePath:      corePath,
		RuntimeParent: runtimeParent,
		Definitions:   proxies,
	})
	if err != nil {
		return Result{}, err
	}
	return RebuildSelected(ctx, proxies, eligible, prober, Options{SnapshotPath: snapshotPath, PreviousSnapshotPath: previousSnapshotPath})
}

func NewMihomoProber(options MihomoOptions) (*MihomoProber, error) {
	options.CorePath = strings.TrimSpace(options.CorePath)
	if options.CorePath == "" {
		return nil, errors.New("ChatGPT capability probe core path is required")
	}
	info, err := os.Stat(options.CorePath)
	if err != nil {
		return nil, fmt.Errorf("inspect ChatGPT capability probe core: %w", err)
	}
	if info.IsDir() {
		return nil, fmt.Errorf("ChatGPT capability probe core %q is a directory", options.CorePath)
	}
	if strings.TrimSpace(options.RuntimeParent) == "" {
		return nil, errors.New("ChatGPT capability probe runtime parent is required")
	}
	if options.Concurrency <= 0 {
		options.Concurrency = 16
	}
	if options.Attempts <= 0 {
		options.Attempts = 2
	}
	if options.RequestTimeout <= 0 {
		options.RequestTimeout = 5 * time.Second
	}
	if options.RetryDelay <= 0 {
		options.RetryDelay = 500 * time.Millisecond
	}
	if strings.TrimSpace(options.OAuthEndpoint) == "" {
		options.OAuthEndpoint = oauthTokenURL
	}
	if strings.TrimSpace(options.OAuthClientID) == "" {
		options.OAuthClientID = oauthClientID
	}
	if strings.TrimSpace(options.StatsigEndpoint) == "" {
		options.StatsigEndpoint = statsigInitializeURL
	}
	if strings.TrimSpace(options.StatsigClientKey) == "" {
		options.StatsigClientKey = statsigClientKey
	}
	if strings.TrimSpace(options.DNSOverHTTPSEndpoint) == "" {
		options.DNSOverHTTPSEndpoint = dnsOverHTTPSEndpoint
	}
	prober := &MihomoProber{options: options, timings: newProbeTimings(), probeOAuth: probeOAuthToken, probeStatsig: requestStatsig}
	prober.probeIPPaths = prober.verifyIPPaths
	if options.EnhancedFilter {
		prober.streamSlots = make(chan struct{}, streamingConcurrency)
		prober.probeStreams = prober.probeStreaming
	}
	return prober, nil
}

func (p *MihomoProber) Probe(ctx context.Context, candidates []Candidate, qualifiedLimit int) ([]Observation, error) {
	if len(candidates) == 0 {
		return nil, errors.New("ChatGPT capability probe candidates are required")
	}
	if p.options.Round != nil {
		if err := p.options.Round.acquire(ctx); err != nil {
			return nil, err
		}
		defer p.options.Round.release()
	}
	var observations []Observation
	var countries map[netip.Addr]string
	if p.timings != nil && p.options.GeoIPPath != "" {
		started := time.Now()
		var err error
		countries, err = geoipCountries(p.options.GeoIPPath, candidates)
		outcome := "ok"
		if err != nil {
			outcome = "unavailable"
		}
		p.recordTiming(ctx, started, probeTiming{Phase: "geoip_lookup", Outcome: outcome}, nil)
	}
	qualified := 0
	for batch := range slices.Chunk(candidates, proxyprobe.BatchSize) {
		remaining := 0
		if qualifiedLimit > 0 {
			remaining = qualifiedLimit - qualified
			if remaining <= 0 {
				break
			}
		}
		cached := make(map[string]Observation)
		if p.options.Round != nil {
			for _, candidate := range batch {
				if observation, ok := p.options.Round.observations[candidate.Fingerprint]; ok {
					cached[candidate.Fingerprint] = observation
				}
			}
		}
		probe := p.batchProbe
		if probe == nil {
			probe = p.probeBatch
		}
		result, err := probe(ctx, batch, len(observations), remaining, countries, cached)
		if err != nil {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		for index := range result {
			observation := &result[index]
			_, observation.Reused = cached[observation.Fingerprint]
			if p.options.Round != nil {
				p.options.Round.observations[observation.Fingerprint] = *observation
			}
		}
		observations = append(observations, result...)
		for _, observation := range result {
			if observation.Available {
				qualified++
			}
		}
	}
	return observations, nil
}

func (p *MihomoProber) probeBatch(ctx context.Context, candidates []Candidate, offset, needed int, countries map[netip.Addr]string, cached map[string]Observation) ([]Observation, error) {
	started := time.Now()
	var names []string
	listeners := make([]int, len(candidates))
	definitions := p.options.Definitions
	if len(definitions) == 0 {
		definitions = make([]map[string]any, 0, len(candidates))
	}
	for index, candidate := range candidates {
		if _, exists := cached[candidate.Fingerprint]; exists {
			continue
		}
		listeners[index] = len(names)
		names = append(names, candidate.Name)
		if len(p.options.Definitions) == 0 {
			candidateDefinitions := candidate.Definitions
			if len(candidateDefinitions) == 0 {
				candidateDefinitions = []map[string]any{candidate.Proxy}
			}
			definitions = append(definitions, candidateDefinitions...)
		}
	}
	var session *proxyprobe.Session
	if len(names) > 0 {
		definitions = proxyprobe.RequiredDefinitions(definitions, names)
		var err error
		session, err = proxyprobe.Start(ctx, definitions, names, proxyprobe.Options{
			CorePath: p.options.CorePath, RuntimeParent: p.options.RuntimeParent,
			RuntimePrefix: "chatgpt-probe-", ListenerPrefix: "chatgpt-probe",
		})
		if err != nil {
			p.recordTiming(ctx, started, probeTiming{Phase: "session_start", Candidates: len(names), Definitions: len(definitions), Outcome: "error"}, nil)
			return nil, err
		}
		p.recordTiming(ctx, started, probeTiming{Phase: "session_start", Candidates: len(names), Definitions: len(definitions), Outcome: "ready"}, nil)
		defer session.Close()
	}

	observations := make([]Observation, len(candidates))
	batch := proxyprobe.RunUntilQualified(ctx, len(candidates), p.options.Concurrency, needed, func(ctx context.Context, index int) bool {
		started := time.Now()
		candidate := candidates[index]
		candidateCtx := ctx
		if p.timings != nil {
			candidateCtx = context.WithValue(ctx, timingCandidate, offset+index+1)
		}
		if observation, ok := cached[candidate.Fingerprint]; ok {
			observations[index] = observation
		} else {
			client, clientErr := session.HTTPClient(listeners[index], p.options.RequestTimeout, true)
			if clientErr != nil {
				observation := Observation{Fingerprint: candidate.Fingerprint}
				if p.options.EnhancedFilter {
					observation.StatsigStatus, observation.StatsigError = statsigTransportFailure, clientErr.Error()
				} else {
					observation.OAuthAdmissionStatus, observation.OAuthError = oauthTransportFailure, clientErr.Error()
				}
				observations[index] = observation
			} else {
				observations[index] = p.probeCandidate(candidateCtx, candidate, client)
				client.CloseIdleConnections()
			}
		}
		if p.timings != nil {
			p.recordTiming(candidateCtx, started, candidateTiming(candidate, countries, observations[index]), nil)
		}
		return observations[index].Available
	})
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if session != nil {
		if err := session.Err(); err != nil {
			return nil, err
		}
	}
	slices.Sort(batch.Completed)
	completed := make([]Observation, 0, len(batch.Completed))
	for _, index := range batch.Completed {
		completed = append(completed, observations[index])
	}
	p.recordTiming(ctx, started, probeTiming{Phase: "batch", Candidates: len(completed)}, nil)
	return completed, nil
}

func SelectableProxyNames(proxies []map[string]any) ([]string, error) {
	return proxyprobe.SelectableNames(proxies)
}

func (p *MihomoProber) probeCandidate(ctx context.Context, candidate Candidate, client *http.Client) Observation {
	started := time.Now()
	verification := p.probeIPPaths(ctx, client)
	observation := Observation{
		Fingerprint:     candidate.Fingerprint,
		Available:       verification.Available && !verification.RegionRejected && ctx.Err() == nil,
		ServiceRejected: verification.RegionRejected,
		IPVerification:  &verification,
	}
	p.recordTiming(ctx, started, probeTiming{
		Phase: "ip_verification", Outcome: timingOutcome(observation), Addresses: len(verification.Paths),
	}, nil)
	if !observation.Available {
		observation.Duration = time.Since(started)
		return observation
	}

	domainStarted := time.Now()
	var statsigResult statsigAttemptResult
	var oauthResult oauthAttemptResult
	if p.options.EnhancedFilter {
		statsigResult = p.probeStatsigAttempts(ctx, client)
		if statsigResult.result.decision == statsigReachable && ctx.Err() == nil {
			oauthResult = p.probeOAuthAttempts(ctx, client)
		}
	} else {
		oauthResult = p.probeOAuthAttempts(ctx, client)
		if oauthResult.result.decision == oauthRegionSupported && ctx.Err() == nil {
			statsigResult = p.probeStatsigAttempts(ctx, client)
		}
	}
	p.recordTiming(ctx, domainStarted, probeTiming{Phase: "domain_pair"}, nil)

	observation = Observation{
		Fingerprint:          candidate.Fingerprint,
		Available:            oauthResult.result.decision == oauthRegionSupported && ctx.Err() == nil,
		ServiceRejected:      oauthResult.result.explicitReject,
		IPVerification:       &verification,
		OAuthAttempts:        oauthResult.attempts,
		OAuthAdmissionStatus: oauthResult.result.decision,
		OAuthHTTPStatus:      oauthResult.result.httpStatus,
		OAuthErrorCode:       oauthResult.result.errorCode,
		OAuthResponseBytes:   oauthResult.responseBytes,
		OAuthError:           errorString(oauthResult.result.err),
		StatsigAttempts:      statsigResult.attempts,
		StatsigStatus:        statsigResult.result.decision,
		StatsigHTTPStatus:    statsigResult.result.httpStatus,
		StatsigErrorCode:     statsigResult.result.errorCode,
		StatsigCountry:       statsigResult.result.country,
		ContentEncoding:      statsigResult.result.contentEncoding,
		CompressedBytes:      statsigResult.compressedBytes,
		DecompressedBytes:    statsigResult.decompressedBytes,
		StatsigError:         errorString(statsigResult.result.err),
	}
	// Keep a measured unsupported country in the diagnostics, but discard partial data.
	if statsigResult.result.decision != statsigReachable && statsigResult.result.decision != statsigUnsupportedCountry {
		observation.StatsigCountry = ""
	}
	if observation.Available && p.probeStreams != nil {
		observation.Streaming = p.probeStreams(ctx, client)
		observation.Available = observation.Streaming.passed()
	}
	observation.Duration = time.Since(started)
	return observation
}

func timingOutcome(observation Observation) string {
	if observation.Available {
		return "qualified"
	}
	if observation.ServiceRejected {
		return "rejected"
	}
	return "unavailable"
}

type oauthAttemptResult struct {
	result        oauthProbeResult
	attempts      int
	responseBytes int64
}

func (p *MihomoProber) probeOAuthAttempts(ctx context.Context, client *http.Client) oauthAttemptResult {
	return p.probeOAuthEndpointAttempts(ctx, client, p.options.OAuthEndpoint)
}

func (p *MihomoProber) probeOAuthEndpointAttempts(ctx context.Context, client *http.Client, endpoint string) oauthAttemptResult {
	var outcome oauthAttemptResult
	for attempt := 1; attempt <= p.options.Attempts; attempt++ {
		started := time.Now()
		attemptCtx, connections := p.traceConnections(ctx)
		outcome.attempts = attempt
		outcome.result = p.probeOAuth(attemptCtx, client, endpoint, p.options.OAuthClientID, p.options.RequestTimeout)
		p.recordTiming(ctx, started, probeTiming{Phase: "oauth", Attempt: attempt, Outcome: outcome.result.decision,
			HTTPStatus: outcome.result.httpStatus, WireBytes: outcome.result.responseBytes}, connections)
		outcome.responseBytes += outcome.result.responseBytes
		if outcome.result.decision == oauthRegionSupported || outcome.result.decision == oauthRegionUnsupported {
			return outcome
		}
		if !waitToRetry(ctx, attempt, p.options.Attempts, started.Add(p.options.RetryDelay)) {
			if ctx.Err() != nil {
				outcome.result.err = ctx.Err()
			}
			return outcome
		}
	}
	return outcome
}

type statsigAttemptResult struct {
	result            statsigProbeResult
	attempts          int
	compressedBytes   int64
	decompressedBytes int64
}

func (p *MihomoProber) probeStatsigAttempts(ctx context.Context, client *http.Client) statsigAttemptResult {
	return p.probeStatsigEndpointAttempts(ctx, client, p.options.StatsigEndpoint)
}

func (p *MihomoProber) probeStatsigEndpointAttempts(ctx context.Context, client *http.Client, endpoint string) statsigAttemptResult {
	var outcome statsigAttemptResult
	for attempt := 1; attempt <= p.options.Attempts; attempt++ {
		started := time.Now()
		attemptCtx, connections := p.traceConnections(ctx)
		outcome.attempts = attempt
		outcome.result = p.probeStatsig(attemptCtx, client, endpoint, p.options.StatsigClientKey, p.options.RequestTimeout)
		if p.options.EnhancedFilter && outcome.result.decision == statsigReachable && !supportedStatsigCountry(outcome.result.country) {
			outcome.result.decision = statsigUnsupportedCountry
			outcome.result.err = fmt.Errorf("Statsig country %q is outside the ChatGPT supported list", outcome.result.country)
		}
		p.recordTiming(ctx, started, probeTiming{Phase: "statsig", Attempt: attempt, Outcome: outcome.result.decision,
			HTTPStatus: outcome.result.httpStatus, WireBytes: outcome.result.compressedBytes,
			DecodedBytes: outcome.result.decompressedBytes, BodyMS: outcome.result.bodyDuration.Milliseconds()}, connections)
		outcome.compressedBytes += outcome.result.compressedBytes
		outcome.decompressedBytes += outcome.result.decompressedBytes
		if outcome.result.decision == statsigReachable || outcome.result.decision == statsigUnsupportedCountry || outcome.result.errorCode == oauthRegionUnsupported {
			return outcome
		}
		if !waitToRetry(ctx, attempt, p.options.Attempts, started.Add(p.options.RetryDelay)) {
			if ctx.Err() != nil {
				outcome.result.err = ctx.Err()
			}
			return outcome
		}
	}
	return outcome
}

func waitToRetry(ctx context.Context, attempt, attempts int, retryAt time.Time) bool {
	if attempt >= attempts || ctx.Err() != nil {
		return false
	}
	// A slow transport may already have spent the retry interval waiting.
	delay := time.Until(retryAt)
	if delay <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return ctx.Err() == nil
	case <-ctx.Done():
		return false
	}
}

func errorString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

type oauthProbeResult struct {
	decision       string
	httpStatus     int
	explicitReject bool
	errorCode      string
	responseBytes  int64
	err            error
}

type oauthTokenRequest struct {
	GrantType    string `json:"grant_type"`
	ClientID     string `json:"client_id"`
	RefreshToken string `json:"refresh_token"`
}

type oauthErrorResponse struct {
	Error struct {
		Code string `json:"code"`
	} `json:"error"`
}

func probeOAuthToken(parent context.Context, client *http.Client, endpoint, clientID string, timeout time.Duration) oauthProbeResult {
	requestURL, err := url.Parse(endpoint)
	if err != nil {
		return oauthTransportError(fmt.Errorf("parse OAuth token URL: %w", err))
	}
	body, err := json.Marshal(oauthTokenRequest{
		GrantType:    "refresh_token",
		ClientID:     clientID,
		RefreshToken: dummyRefreshToken,
	})
	if err != nil {
		return oauthTransportError(fmt.Errorf("encode OAuth token probe: %w", err))
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, requestURL.String(), strings.NewReader(string(body)))
	if err != nil {
		return oauthTransportError(fmt.Errorf("create OAuth token probe: %w", err))
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "localClash-chatgpt-capability/1")
	resp, err := client.Do(req)
	if err != nil {
		return oauthTransportError(err)
	}
	defer resp.Body.Close()

	counted := &countingReader{reader: resp.Body}
	response, decodeErr := decodeOAuthError(counted)
	result := oauthProbeResult{httpStatus: resp.StatusCode, responseBytes: counted.count}
	if decodeErr != nil {
		result.decision = oauthUnexpectedResponse
		result.err = fmt.Errorf("decode OAuth token response (HTTP %d): %w", resp.StatusCode, decodeErr)
		return result
	}
	result.errorCode = strings.TrimSpace(response.Error.Code)
	switch {
	case resp.StatusCode == http.StatusUnauthorized && result.errorCode == "token_expired":
		result.decision = oauthRegionSupported
		return result
	case resp.StatusCode == http.StatusForbidden && result.errorCode == oauthRegionUnsupported:
		result.decision = oauthRegionUnsupported
		result.explicitReject = true
		result.err = errors.New("OAuth token endpoint rejected the egress region")
		return result
	default:
		result.decision = oauthUnexpectedResponse
		result.err = fmt.Errorf("OAuth token endpoint returned unexpected HTTP %d error code %q", resp.StatusCode, result.errorCode)
		return result
	}
}

func decodeOAuthError(reader io.Reader) (oauthErrorResponse, error) {
	var response oauthErrorResponse
	decoder := json.NewDecoder(reader)
	if err := decoder.Decode(&response); err != nil {
		return oauthErrorResponse{}, err
	}
	if response.Error.Code == "" {
		return oauthErrorResponse{}, errors.New("OAuth token response is missing error.code")
	}
	if token, err := decoder.Token(); err != io.EOF {
		if err != nil {
			return oauthErrorResponse{}, err
		}
		return oauthErrorResponse{}, fmt.Errorf("unexpected JSON token after OAuth token response: %v", token)
	}
	return response, nil
}

func oauthTransportError(err error) oauthProbeResult {
	return oauthProbeResult{decision: oauthTransportFailure, err: err}
}

type statsigProbeResult struct {
	decision          string
	httpStatus        int
	explicitReject    bool
	errorCode         string
	country           string
	contentEncoding   string
	compressedBytes   int64
	decompressedBytes int64
	bodyDuration      time.Duration
	err               error
}

func requestStatsig(parent context.Context, client *http.Client, endpoint, clientKey string, timeout time.Duration) statsigProbeResult {
	requestURL, err := url.Parse(endpoint)
	if err != nil {
		return statsigTransportError(fmt.Errorf("parse Statsig initialize URL: %w", err))
	}
	query := requestURL.Query()
	query.Set("k", clientKey)
	query.Set("st", "localclash")
	query.Set("sv", "1")
	requestURL.RawQuery = query.Encode()
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, requestURL.String(), strings.NewReader("{}"))
	if err != nil {
		return statsigTransportError(err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Accept-Encoding", "br")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Statsig-Api-Key", clientKey)
	req.Header.Set("User-Agent", "localClash-chatgpt-capability/1")
	resp, err := client.Do(req)
	if err != nil {
		return statsigTransportError(err)
	}
	defer resp.Body.Close()
	result := statsigProbeResult{
		httpStatus:      resp.StatusCode,
		contentEncoding: strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Encoding"))),
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		result.decision = statsigRejected
		result.explicitReject = true
		if response, err := decodeOAuthError(resp.Body); err == nil {
			result.errorCode = strings.TrimSpace(response.Error.Code)
		}
		result.err = fmt.Errorf("Statsig initialize rejected the probe (HTTP %d)", resp.StatusCode)
		return result
	}
	if resp.StatusCode != http.StatusOK {
		result.decision = statsigUnexpectedResponse
		result.err = fmt.Errorf("Statsig initialize returned HTTP %d", resp.StatusCode)
		return result
	}
	if result.contentEncoding != "br" {
		result.decision = statsigUnexpectedResponse
		result.err = fmt.Errorf("Statsig initialize did not return required Brotli encoding (content-encoding=%q)", result.contentEncoding)
		return result
	}
	compressed := &countingReader{reader: io.LimitReader(resp.Body, statsigMaxCompressedBytes+1)}
	decompressed := &countingReader{reader: io.LimitReader(brotli.NewReader(compressed), statsigMaxDecompressedBytes+1)}
	bodyStarted := time.Now()
	country, decodeErr := readStatsigCountry(decompressed)
	result.bodyDuration = time.Since(bodyStarted)
	result.compressedBytes = compressed.count
	result.decompressedBytes = decompressed.count
	if compressed.count > statsigMaxCompressedBytes {
		result.decision = statsigReadLimitExceeded
		result.err = fmt.Errorf("Statsig initialize compressed response exceeds %d bytes", statsigMaxCompressedBytes)
		return result
	}
	if decompressed.count > statsigMaxDecompressedBytes {
		result.decision = statsigReadLimitExceeded
		result.err = fmt.Errorf("Statsig initialize decompressed response exceeds %d bytes", statsigMaxDecompressedBytes)
		return result
	}
	if decodeErr != nil {
		result.decision = statsigUnexpectedResponse
		result.err = fmt.Errorf("decode Statsig initialize response: %w", decodeErr)
		return result
	}
	result.decision = statsigReachable
	result.country = country
	return result
}

func statsigTransportError(err error) statsigProbeResult {
	return statsigProbeResult{decision: statsigTransportFailure, err: err}
}

func readStatsigCountry(reader io.Reader) (string, error) {
	decoder := json.NewDecoder(reader)
	token, err := decoder.Token()
	if err != nil {
		return "", err
	}
	if token != json.Delim('{') {
		return "", errors.New("Statsig initialize response must be a JSON object")
	}
	var country string
	for decoder.More() {
		keyToken, err := decoder.Token()
		if err != nil {
			return "", err
		}
		key, ok := keyToken.(string)
		if !ok {
			return "", errors.New("Statsig initialize response contains a non-string object key")
		}
		if key == "derived_fields" {
			var fields struct {
				Country string `json:"country"`
			}
			if err := decoder.Decode(&fields); err != nil {
				return "", err
			}
			country = strings.ToUpper(strings.TrimSpace(fields.Country))
			continue
		}
		if err := skipStatsigField(decoder); err != nil {
			return "", err
		}
	}
	if _, err := decoder.Token(); err != nil {
		return "", err
	}
	if token, err := decoder.Token(); err != io.EOF {
		if err != nil {
			return "", err
		}
		return "", fmt.Errorf("unexpected JSON token after Statsig initialize response: %v", token)
	}
	if country == "" {
		return "", errors.New("Statsig initialize response is missing derived_fields.country")
	}
	return country, nil
}

func skipStatsigField(decoder *json.Decoder) error {
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	container, ok := token.(json.Delim)
	if !ok {
		return nil
	}
	if container != '{' && container != '[' {
		return fmt.Errorf("unexpected JSON delimiter %q", container)
	}
	// Decode one entry at a time so a large configuration array or object
	// does not have to fit in the decoder's buffer as a single value.
	var ignored ignoredStatsigField
	for decoder.More() {
		if container == '{' {
			if _, err := decoder.Token(); err != nil {
				return err
			}
		}
		if err := decoder.Decode(&ignored); err != nil {
			return err
		}
	}
	_, err = decoder.Token()
	return err
}

// Decoder validates the complete value before calling UnmarshalJSON. Discarding
// it here avoids creating a Go value for every token in the feature config.
type ignoredStatsigField struct{}

func (*ignoredStatsigField) UnmarshalJSON([]byte) error { return nil }

type countingReader struct {
	reader io.Reader
	count  int64
}

func (r *countingReader) Read(data []byte) (int, error) {
	n, err := r.reader.Read(data)
	r.count += int64(n)
	return n, err
}
