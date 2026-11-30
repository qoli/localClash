package poolprepare

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"sort"
	"time"

	"localclash/internal/capability"
	"localclash/internal/chatgptavailable"
	"localclash/internal/poolcontract"
	"localclash/internal/proxyprobe"
)

const (
	autoYouTubeProbeURL = "https://www.youtube.com/generate_204"
	autoPoolMinimum     = 8
)

var overseasDoH = []string{"https://1.1.1.1/dns-query", "https://8.8.8.8/dns-query"}

type measurement struct {
	index    int
	worstDoH time.Duration
	youtube  *youtubeObservation
	enhanced *enhancedObservation
}

func (result measurement) basicQualified() bool {
	return result.worstDoH > 0 && result.youtube != nil && result.youtube.HTTPStatus == http.StatusNoContent
}

func (result measurement) qualified() bool {
	return result.basicQualified() && (result.enhanced == nil || result.enhanced.passed())
}

type autoBatchResult struct {
	completed    []measurement
	filledAt     time.Time
	drainedCount int
}

func qualifyAuto(ctx context.Context, input poolcontract.Input, names []string, opts Options) (capability.Result, error) {
	return qualifyAutoWithProbe(ctx, input, names, opts, probeAutoBatch)
}

func qualifyAutoWithProbe(ctx context.Context, input poolcontract.Input, names []string, opts Options,
	probe func(context.Context, []map[string]any, []autoCandidate, int, Options) (autoBatchResult, error)) (capability.Result, error) {
	start := time.Now()
	previous := previousAutoPriority(opts.RuntimeDir, input.Revision)
	history, historyErr := readAutoHistory(opts.RuntimeDir)
	representatives, prioritized, matches, err := autoCandidates(input.Proxies, names, previous, history)
	if err != nil {
		return capability.Result{}, err
	}
	result := capability.Result{
		Profile: poolcontract.AutoCapability, Candidates: len(names),
		PrioritizedCount:  prioritized,
		DeduplicatedCount: len(names) - len(representatives),
		AutoQuality:       &capability.AutoQuality{HistoryMatches: matches},
	}
	if opts.EnhancedFilter {
		result.AutoQuality.Enhanced = &capability.EnhancedProbeSummary{Checks: make(map[string]capability.NetworkProbeSummary)}
	}
	probeCandidates := representatives
	if opts.EnhancedFilter && opts.VideoDegraded != nil {
		probeCandidates = slices.DeleteFunc(slices.Clone(representatives), func(candidate autoCandidate) bool {
			return opts.VideoDegraded[candidate.name]
		})
		skipped := len(representatives) - len(probeCandidates)
		result.AutoQuality.VideoDegradedSkipped = &skipped
	}
	var qualified, basicQualified []measurement
	offset := 0
	for batch := range slices.Chunk(probeCandidates, proxyprobe.BatchSize) {
		remaining := poolcontract.AutoLimit - len(qualified)
		if remaining <= 0 {
			break
		}
		measured, err := probe(ctx, input.Proxies, batch, remaining, opts)
		if err != nil {
			return capability.Result{}, err
		}
		result.Probed += len(measured.completed)
		if !measured.filledAt.IsZero() {
			result.AutoQuality.FillDurationMS = measured.filledAt.Sub(start).Milliseconds()
			result.AutoQuality.DrainedCount = measured.drainedCount
		}
		for _, attempt := range measured.completed {
			candidate := batch[attempt.index]
			if attempt.youtube != nil {
				attempt.youtube.Node = candidate.name
				result.AutoQuality.YouTube.Probed++
				if attempt.youtube.HTTPStatus == http.StatusNoContent {
					result.AutoQuality.YouTube.Passed++
				}
			}
			if attempt.enhanced != nil {
				attempt.enhanced.record(result.AutoQuality.Enhanced)
			}
			history[candidate.fingerprint] = history[candidate.fingerprint].afterProbe(attempt)
			attempt.index += offset
			if attempt.qualified() {
				qualified = append(qualified, attempt)
			}
			if attempt.basicQualified() {
				basicQualified = append(basicQualified, attempt)
			}
		}
		offset += len(batch)
	}
	result.AutoQuality.BasicQualifiedCount = len(basicQualified)
	if opts.EnhancedFilter && len(qualified) < autoPoolMinimum {
		qualified = basicQualified
		result.AutoQuality.UsedBasicFallback = true
	}
	result.UnprobedCount = len(probeCandidates) - result.Probed
	result.ObservedQualifiedCount = len(qualified)
	result.UnavailableCount = result.Probed - result.ObservedQualifiedCount
	limit := min(len(qualified), poolcontract.AutoLimit)
	result.AutoQuality.FirstQualified = summarizeDoH(qualified[:limit])
	rankByDoH(qualified)
	selected := qualified[:limit]
	result.AutoQuality.Selected = summarizeDoH(selected)
	if len(qualified) < autoPoolMinimum {
		// Admission falls back to every selectable subscription exit, including
		// failed probes, equivalent definitions, and video-degraded exits. The
		// filtered-pool cap must not turn this last tier into a partial pool.
		result.Qualified = slices.Clone(names)
		result.RetainedCount = len(result.Qualified) - result.ObservedQualifiedCount
		result.AutoQuality.UsedAllFallback = true
	} else {
		for _, entry := range selected {
			result.Qualified = append(result.Qualified, probeCandidates[entry.index].name)
		}
	}
	result.QualifiedCount = len(result.Qualified)
	if err := ctx.Err(); err != nil {
		return capability.Result{}, err
	}
	if result.Probed > 0 && opts.RuntimeDir != "" {
		historyErr = errors.Join(historyErr, writeAutoHistory(opts.RuntimeDir, representatives, history))
	}
	if historyErr != nil {
		result.AutoQuality.HistoryWarning = historyErr.Error()
	}
	result.DurationMS = time.Since(start).Milliseconds()
	return result, nil
}

func rankByDoH(measured []measurement) {
	sort.Slice(measured, func(i, j int) bool {
		if measured[i].worstDoH == measured[j].worstDoH {
			return measured[i].index < measured[j].index
		}
		return measured[i].worstDoH < measured[j].worstDoH
	})
}

func summarizeDoH(measured []measurement) capability.DoHLatencySummary {
	if len(measured) == 0 {
		return capability.DoHLatencySummary{}
	}
	latencies := make([]time.Duration, len(measured))
	for index, entry := range measured {
		latencies[index] = entry.worstDoH
	}
	slices.Sort(latencies)
	count := len(latencies)
	return capability.DoHLatencySummary{
		P50MS: latencies[(count+1)/2-1].Milliseconds(),
		P90MS: latencies[(count*9+9)/10-1].Milliseconds(),
		MaxMS: latencies[count-1].Milliseconds(),
	}
}

func probeAutoBatch(ctx context.Context, proxies []map[string]any, candidates []autoCandidate, needed int, opts Options) (autoBatchResult, error) {
	names := make([]string, len(candidates))
	for index, candidate := range candidates {
		names[index] = candidate.name
	}
	session, err := proxyprobe.Start(ctx, proxies, names, proxyprobe.Options{
		CorePath: opts.CorePath, RuntimeParent: opts.ProbeDir, RuntimePrefix: "auto-pool-probe-",
	})
	if err != nil {
		return autoBatchResult{}, err
	}
	defer session.Close()
	measured := runAutoProbes(ctx, len(names), opts.Concurrency, needed, func(ctx context.Context, index int) measurement {
		client, err := session.HTTPClient(index, 5*time.Second, true)
		if err != nil {
			return measurement{}
		}
		defer client.CloseIdleConnections()
		measured := measureAuto(ctx, client)
		if opts.EnhancedFilter && measured.basicQualified() {
			observation := measureEnhanced(ctx, client)
			measured.enhanced = &observation
		}
		return measured
	})
	if err := ctx.Err(); err != nil {
		return autoBatchResult{}, err
	}
	return measured, session.Err()
}

func runAutoProbes(ctx context.Context, count, concurrency, needed int, probe func(context.Context, int) measurement) autoBatchResult {
	completed := make(chan measurement)
	var measured autoBatchResult
	next, inFlight, qualified := 0, 0, 0
	dispatch := func() {
		index := next
		next++
		inFlight++
		go func() {
			result := probe(ctx, index)
			result.index = index
			completed <- result
		}()
	}
	for next < min(concurrency, count) && ctx.Err() == nil {
		dispatch()
	}
	for inFlight > 0 {
		attempt := <-completed
		inFlight--
		measured.completed = append(measured.completed, attempt)
		if attempt.qualified() {
			qualified++
			if qualified == needed {
				measured.filledAt = time.Now()
				measured.drainedCount = inFlight
			}
		}
		if qualified < needed && next < count && ctx.Err() == nil {
			dispatch()
		}
	}
	return measured
}

func measureAuto(ctx context.Context, client *http.Client) measurement {
	status, err := headStatus(ctx, client, poolcontract.AutoHTTPSProbeURL)
	if err != nil || status != poolcontract.AutoHTTPSProbeStatus {
		return measurement{}
	}

	youtube := make(chan youtubeObservation, 1)
	go func() {
		youtube <- measureYouTube(ctx, client)
	}()
	worstDoH := measureDoH(ctx, client)
	observation := <-youtube
	return measurement{worstDoH: worstDoH, youtube: &observation}
}

func headStatus(ctx context.Context, client *http.Client, target string) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, target, nil)
	if err != nil {
		return 0, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	resp.Body.Close()
	return resp.StatusCode, nil
}

func measureYouTube(ctx context.Context, client *http.Client) youtubeObservation {
	start := time.Now()
	status, err := headStatus(ctx, client, autoYouTubeProbeURL)
	finished := time.Now()
	result := youtubeObservation{
		CheckedAt:  finished.UTC(),
		DurationMS: finished.Sub(start).Milliseconds(),
		HTTPStatus: status,
	}
	if err != nil {
		var networkError net.Error
		if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &networkError) && networkError.Timeout()) {
			result.Error = "timeout"
		} else {
			result.Error = "transport_error"
		}
	}
	return result
}

func measureDoH(ctx context.Context, client *http.Client) time.Duration {
	var worst time.Duration
	for _, endpoint := range overseasDoH {
		for _, kind := range []uint16{1, 28} {
			start := time.Now()
			if !queryDoH(ctx, client, endpoint, kind) {
				return 0
			}
			worst = max(worst, time.Since(start))
		}
	}
	return worst
}

func queryDoH(ctx context.Context, client *http.Client, endpoint string, kind uint16) bool {
	query := []byte{0, 0, 1, 0, 0, 1, 0, 0, 0, 0, 0, 0}
	query = append(query, "\x03www\x06google\x03com\x00"...)
	query = binary.BigEndian.AppendUint16(query, kind)
	query = binary.BigEndian.AppendUint16(query, 1)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"?dns="+base64.RawURLEncoding.EncodeToString(query), nil)
	if err != nil {
		return false
	}
	req.Header.Set("Accept", "application/dns-message")
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "application/dns-message" {
		return false
	}
	// The DNS wire format has a 16-bit maximum message size.
	body, err := io.ReadAll(io.LimitReader(resp.Body, 65536))
	return err == nil && len(body) < 65536 && hasAddressAnswer(body, kind)
}

func hasAddressAnswer(data []byte, kind uint16) bool {
	if len(data) < 12 || binary.BigEndian.Uint16(data) != 0 || data[2]&0x82 != 0x80 || data[3]&15 != 0 {
		return false
	}
	at := 12
	for range binary.BigEndian.Uint16(data[4:]) {
		at = skipDNSName(data, at) + 4
		if at > len(data) {
			return false
		}
	}
	for range binary.BigEndian.Uint16(data[6:]) {
		at = skipDNSName(data, at)
		if at+10 > len(data) {
			return false
		}
		recordType := binary.BigEndian.Uint16(data[at:])
		class := binary.BigEndian.Uint16(data[at+2:])
		length := int(binary.BigEndian.Uint16(data[at+8:]))
		at += 10 + length
		if at > len(data) {
			return false
		}
		if recordType == kind && class == 1 && (kind == 1 && length == 4 || kind == 28 && length == 16) {
			return true
		}
	}
	return false
}

func skipDNSName(data []byte, at int) int {
	for at < len(data) {
		label := data[at]
		switch {
		case label == 0:
			return at + 1
		case label&0xc0 == 0xc0 && at+1 < len(data):
			return at + 2
		case label > 63:
			return len(data) + 1
		}
		at += 1 + int(label)
	}
	return len(data) + 1
}

// Qualify measures a single pool in an isolated Mihomo process.
func Qualify(ctx context.Context, pool poolcontract.Pool, input poolcontract.Input, opts Options) (capability.Result, error) {
	if opts.Concurrency < 0 {
		return capability.Result{}, fmt.Errorf("probe concurrency must be positive")
	}
	names, err := proxyprobe.SelectableNames(input.Proxies)
	if err != nil {
		return capability.Result{}, err
	}
	if opts.Concurrency == 0 {
		opts.Concurrency = DefaultConcurrency
	}
	switch pool.Capability {
	case poolcontract.SMTPCapability:
		return qualifySMTP(ctx, input, names, opts)
	case poolcontract.BulkCapability:
		if !opts.EnhancedFilter {
			return poolcontract.BulkSeed(names), nil
		}
		return qualifyBulk(ctx, input, names, opts)
	case poolcontract.AutoCapability:
		return qualifyAuto(ctx, input, names, opts)
	case poolcontract.ChatGPTCapability:
		prober, err := chatgptavailable.NewMihomoProber(chatgptavailable.MihomoOptions{
			CorePath: opts.CorePath, RuntimeParent: opts.ProbeDir,
			GeoIPPath:   filepath.Join(opts.RuntimeDir, "geoip.dat"),
			Definitions: input.Proxies, Concurrency: opts.Concurrency,
			EnhancedFilter: opts.EnhancedFilter,
		})
		if err != nil {
			return capability.Result{}, err
		}
		snapshot := filepath.Join(opts.ProbeDir, pool.Provider+".json")
		result, err := chatgptavailable.RebuildSelected(ctx, input.Proxies, names, prober, chatgptavailable.Options{
			SnapshotPath: snapshot, VerifyStreaming: opts.EnhancedFilter,
		})
		if err == nil && opts.EnhancedFilter && len(result.Qualified) == 0 {
			result.DiscardedEmpty = true
			result.SnapshotPath = ""
		}
		return result, err
	default:
		return capability.Result{}, fmt.Errorf("unsupported pool %q", pool.Capability)
	}
}
