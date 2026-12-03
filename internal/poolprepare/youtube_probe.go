package poolprepare

import (
	"context"
	"net/http"
	"os"
	"time"

	"localclash/internal/capability"
	"localclash/internal/poolcontract"
	"localclash/internal/proxyprobe"
)

type bulkMeasurement struct {
	index       int
	http        measurement
	mbps        float64
	mediaProbed bool
	mediaStage  string
	mediaSteps  []capability.MediaProbeStep
	finishedAt  time.Time
}

func (attempt bulkMeasurement) httpQualified() bool {
	return attempt.http.worstTTFB() > 0 &&
		attempt.http.cloudflare.Error == "" && attempt.http.cloudflare.HTTPStatus == http.StatusNoContent &&
		attempt.http.youtube.Error == "" && attempt.http.youtube.HTTPStatus == http.StatusNoContent
}

func (attempt bulkMeasurement) qualified() bool {
	return attempt.httpQualified() && attempt.mediaProbed && attempt.mediaStage == "" && attempt.mbps >= bulkHDMbps
}

func measureBulkHTTP(ctx context.Context, client *http.Client) measurement {
	cloudflare := measureHTTPHead(ctx, client, poolcontract.AutoHTTPSProbeURL)
	if cloudflare.Error != "" || cloudflare.HTTPStatus != poolcontract.AutoHTTPSProbeStatus {
		return measurement{cloudflare: &cloudflare}
	}
	youtube := measureHTTPHead(ctx, client, autoYouTubeProbeURL)
	return measurement{cloudflare: &cloudflare, youtube: &youtube}
}

func measureBulkHTTPBatch(ctx context.Context, count, concurrency, needed int, probe func(context.Context, int) measurement) []bulkMeasurement {
	attempts := make([]bulkMeasurement, count)
	batch := proxyprobe.RunUntilQualified(ctx, count, concurrency, needed, func(ctx context.Context, index int) bool {
		attempts[index] = bulkMeasurement{index: index, http: probe(ctx, index), finishedAt: time.Now().UTC()}
		return attempts[index].httpQualified()
	})
	completed := make(map[int]bool, len(batch.Completed))
	for _, index := range batch.Completed {
		completed[index] = true
	}
	var measured []bulkMeasurement
	for index, attempt := range attempts {
		if completed[index] {
			measured = append(measured, attempt)
		}
	}
	return measured
}

// Media remains serial to avoid measuring contention created by the probe.
// A successful HEAD alone never qualifies an exit for the bulk pool.
func measureBulkMediaBatch(ctx context.Context, heads []bulkMeasurement, needed int, probe func(context.Context, int) (float64, string)) []bulkMeasurement {
	var measured []bulkMeasurement
	qualified := 0
	for index, attempt := range heads {
		if ctx.Err() != nil || qualified >= needed {
			break
		}
		attempt.mediaProbed = true
		attempt.mbps, attempt.mediaStage = probe(ctx, index)
		attempt.finishedAt = time.Now().UTC()
		measured = append(measured, attempt)
		if attempt.qualified() {
			qualified++
		}
	}
	return measured
}

func probeBulkHTTPBatch(ctx context.Context, proxies []map[string]any, candidates []autoCandidate, needed int, opts Options) ([]bulkMeasurement, error) {
	names := make([]string, len(candidates))
	for i, candidate := range candidates {
		names[i] = candidate.name
	}
	session, err := proxyprobe.Start(ctx, proxyprobe.RequiredDefinitions(proxies, names), names, proxyprobe.Options{
		CorePath: opts.CorePath, RuntimeParent: opts.ProbeDir, RuntimePrefix: "youtube-http-",
	})
	if err != nil {
		return nil, err
	}
	defer session.Close()
	clients := make([]*http.Client, len(candidates))
	for index := range clients {
		client, err := session.HTTPClient(index, 5*time.Second, true)
		if err != nil {
			return nil, err
		}
		clients[index] = client
		defer client.CloseIdleConnections()
	}
	measured := measureBulkHTTPBatch(ctx, len(candidates), opts.Concurrency, needed, func(ctx context.Context, index int) measurement {
		attempt := measureBulkHTTP(ctx, clients[index])
		if !opts.autoEgressFresh[candidates[index].fingerprint] {
			egress := measureEgressIP(ctx, clients[index], autoEgressURL)
			attempt.egress = &egress
		}
		return attempt
	})
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return measured, session.Err()
}

func probeBulkMediaBatch(ctx context.Context, proxies []map[string]any, candidates []autoCandidate, heads []bulkMeasurement, needed int, opts Options) ([]bulkMeasurement, error) {
	names := make([]string, len(candidates))
	for i, candidate := range candidates {
		names[i] = candidate.name
	}
	session, err := proxyprobe.Start(ctx, proxyprobe.RequiredDefinitions(proxies, names), names, proxyprobe.Options{
		CorePath: opts.CorePath, RuntimeParent: opts.ProbeDir, RuntimePrefix: "youtube-bulk-",
	})
	if err != nil {
		return nil, err
	}
	defer session.Close()
	clients := make([]*http.Client, len(candidates))
	for index := range clients {
		client, err := session.HTTPClient(index, 20*time.Second, true)
		if err != nil {
			return nil, err
		}
		clients[index] = client
		defer client.CloseIdleConnections()
	}
	traces := make([]bulkMediaTrace, len(candidates))
	measured := measureBulkMediaBatch(ctx, heads, needed, func(ctx context.Context, index int) (float64, string) {
		trace := &traces[index]
		trace.candidate, trace.output = candidates[index].name, os.Stderr
		return measureBulkVideo(context.WithValue(ctx, bulkMediaTraceKey{}, trace), clients[index])
	})
	for index := range measured {
		measured[index].mediaSteps = traces[index].steps
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return measured, session.Err()
}
