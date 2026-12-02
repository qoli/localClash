package poolprepare

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"slices"
	"time"

	"localclash/internal/capability"
	"localclash/internal/poolcontract"
	"localclash/internal/proxyprobe"
)

// YouTube's existing sustained-rate qualification, in decimal Mbps.
const bulkHDMbps = 5
const bulk4KMbps = 20

type bulkPrefilter struct {
	probe     func(context.Context, []map[string]any, []autoCandidate, int, Options) ([]bulkMeasurement, error)
	media     func(context.Context, []map[string]any, []autoCandidate, []bulkMeasurement, int, Options) ([]bulkMeasurement, error)
	geography func(context.Context, []map[string]any, []autoCandidate, map[string]autoObservation, Options) (autoGeoResult, error)
}

func (filter bulkPrefilter) Probe(ctx context.Context, request ProbeRequest) (ProbeReport, error) {
	input, names, opts := request.Input, request.Names, request.Options
	result := capability.Result{Profile: poolcontract.BulkCapability, Candidates: len(names),
		BulkQuality: &capability.BulkQuality{}, BulkTiers: map[string]string{}}
	if !opts.EnhancedFilter {
		result.UnprobedCount = len(names)
		return ProbeReport{Stages: []ProbeStage{{ID: StageYouTube, Measurements: result}}}, nil
	}
	candidates, err := autoPoolCandidates(input.Proxies, names)
	if err != nil {
		return ProbeReport{}, err
	}
	history, err := readBulkHistory(opts.RuntimeDir, input.Revision, candidates)
	if err != nil {
		return ProbeReport{}, err
	}
	probes := make(map[string]autoObservation, len(history))
	for fingerprint, observation := range history {
		probes[fingerprint] = observation.Probe
	}
	reused, err := reuseBulkGeography(opts.RuntimeDir, candidates, probes)
	if err != nil {
		return ProbeReport{}, err
	}
	result.BulkQuality.EgressHistoryReused = reused
	geography := filter.geography
	if geography == nil {
		geography = func(ctx context.Context, proxies []map[string]any, candidates []autoCandidate, probes map[string]autoObservation, opts Options) (autoGeoResult, error) {
			return preparePoolGeography(ctx, proxies, candidates, probes, opts, func() error {
				return writeBulkHistory(opts.RuntimeDir, candidates, history, probes)
			})
		}
	}
	geo, err := geography(ctx, input.Proxies, candidates, probes, opts)
	if err != nil {
		return ProbeReport{}, fmt.Errorf("YouTube pool geography: %w", err)
	}
	comparePrior := func(a, b autoCandidate) int {
		return cmp.Compare(poolcontract.BulkWeight(history[b.fingerprint].tier()), poolcontract.BulkWeight(history[a.fingerprint].tier()))
	}
	mode, prioritized, matches := orderProbeCandidates(candidates, probes, geo.locations, time.Now(), comparePrior)
	if mode == "local_history_geo_rotation" {
		candidates = interleaveOldest(candidates, probes)
	}
	target := max(request.Policy.Minimum, request.Policy.QualifiedLimit)
	geo.summary.Strategy, geo.summary.Universe = mode, len(names)
	geo.summary.MinimumProbes = minimumPoolSample(len(names), target)
	geo.summary.AvailableCandidates = len(candidates)
	result.PrioritizedCount = prioritized
	quality := result.BulkQuality
	quality.Sampling, quality.HistoryMatches = &geo.summary, matches
	opts.autoEgressFresh = geo.fresh
	probe, media := filter.probe, filter.media
	if probe == nil {
		probe = probeBulkHTTPBatch
	}
	if media == nil {
		media = probeBulkMediaBatch
	}
	var qualified, pending []bulkMeasurement
	evidenceIndex := make(map[int]int)
	tiers := make(map[string]string)
	qualificationStart := time.Now()
	httpPassed := 0
	for offset := 0; offset < len(candidates); {
		if result.Probed >= geo.summary.MinimumProbes && len(qualified) >= target {
			break
		}
		count := min(proxyprobe.BatchSize, len(candidates)-offset)
		needed := 0
		if result.Probed < geo.summary.MinimumProbes {
			count = min(count, geo.summary.MinimumProbes-result.Probed)
		} else {
			needed = target - len(qualified)
		}
		started := time.Now()
		measured, err := probe(ctx, input.Proxies, candidates[offset:offset+count], needed, opts)
		quality.HTTPDurationMS += time.Since(started).Milliseconds()
		if err != nil {
			return ProbeReport{}, err
		}
		for _, attempt := range measured {
			attempt.index += offset
			candidate := candidates[attempt.index]
			result.Probed++
			if candidate.exploration {
				quality.ExploredCount++
			}
			recordBulkHTTP(quality, candidate.name, attempt)
			if attempt.finishedAt.IsZero() {
				attempt.finishedAt = time.Now().UTC()
			}
			current := history[candidate.fingerprint]
			current.Probe = probes[candidate.fingerprint]
			current = current.afterProbe(attempt)
			history[candidate.fingerprint], probes[candidate.fingerprint] = current, current.Probe
			place := geo.locations[candidate.fingerprint]
			evidence := capability.PoolProbeEvidence{Name: candidate.name, Position: attempt.index + 1,
				Exploration: candidate.exploration, Country: place.Country,
				BasicQualified: attempt.httpQualified(), WorstTTFBNS: int64(attempt.http.worstTTFB()), MediaStage: "skipped_http"}
			if place.Known {
				evidence.DistanceKM = &place.DistanceKM
			}
			if attempt.httpQualified() {
				evidence.MediaStage = "not_probed"
				httpPassed++
				pending = append(pending, attempt)
			} else {
				result.UnavailableCount++
			}
			evidenceIndex[attempt.index] = len(geo.summary.Probes)
			geo.summary.Probes = append(geo.summary.Probes, evidence)
		}
		offset += len(measured)
		// The complete HTTP sample is known before ranking any media candidate,
		// including when the minimum sample spans multiple isolated-core batches.
		if result.Probed < geo.summary.MinimumProbes && offset < len(candidates) {
			continue
		}
		slices.SortStableFunc(pending, func(a, b bulkMeasurement) int {
			ca, cb := candidates[a.index], candidates[b.index]
			failedA, failedB := probes[ca.fingerprint].ConsecutiveFailures > 0, probes[cb.fingerprint].ConsecutiveFailures > 0
			if failedA != failedB {
				if failedA {
					return 1
				}
				return -1
			}
			if prior := comparePrior(ca, cb); prior != 0 {
				return prior
			}
			if latency := compareBulkTTFB(a, b); latency != 0 {
				return latency
			}
			return a.index - b.index
		})
		// Explore unseen throughput even when known members fill the video quota.
		// Reuse the same oldest-slot rule, with the last video attempt as its clock.
		mediaExploration := make(map[int]bool)
		if mode == "local_history_geo_rotation" {
			ordered := make([]autoCandidate, len(pending))
			byName := make(map[string]bulkMeasurement, len(pending))
			for i, attempt := range pending {
				ordered[i] = candidates[attempt.index]
				byName[ordered[i].name] = attempt
			}
			now := time.Now()
			ordered = interleaveOldestBy(ordered, quality.MediaProbed, func(candidate autoCandidate) time.Time {
				checked := history[candidate.fingerprint].Checked
				if checked.After(now) {
					return time.Time{}
				}
				return checked
			})
			for i, candidate := range ordered {
				pending[i] = byName[candidate.name]
				mediaExploration[pending[i].index] = candidate.exploration
			}
		}
		for batch := range slices.Chunk(pending, proxyprobe.BatchSize) {
			if len(qualified) >= target {
				break
			}
			batchCandidates := make([]autoCandidate, len(batch))
			for i, attempt := range batch {
				batchCandidates[i] = candidates[attempt.index]
			}
			started := time.Now()
			measured, err := media(ctx, input.Proxies, batchCandidates, batch, target-len(qualified), opts)
			quality.MediaDurationMS += time.Since(started).Milliseconds()
			if err != nil {
				return ProbeReport{}, err
			}
			for _, attempt := range measured {
				candidate := candidates[attempt.index]
				quality.MediaProbed++
				if mediaExploration[attempt.index] {
					quality.MediaExploredCount++
				}
				switch attempt.mediaStage {
				case "resolve":
					quality.ResolveFailures++
				case "range":
					quality.RangeFailures++
				default:
					if attempt.mbps < bulkHDMbps {
						quality.BelowTarget++
					}
				}
				current := history[candidate.fingerprint].afterProbe(attempt)
				history[candidate.fingerprint], probes[candidate.fingerprint] = current, current.Probe
				evidence := &geo.summary.Probes[evidenceIndex[attempt.index]]
				evidence.MediaExploration = mediaExploration[attempt.index]
				evidence.Qualified, evidence.ThroughputMbps, evidence.ThroughputTier, evidence.MediaStage = attempt.qualified(), &attempt.mbps, current.tier(), attempt.mediaStage
				if attempt.qualified() {
					qualified = append(qualified, attempt)
					tiers[candidate.name] = current.tier()
				} else {
					result.UnavailableCount++
				}
			}
		}
		pending = nil
	}
	if err := ctx.Err(); err != nil {
		return ProbeReport{}, err
	}
	geo.summary.QualificationDurationMS = time.Since(qualificationStart).Milliseconds()
	if opts.RuntimeDir != "" {
		if err := writeBulkHistory(opts.RuntimeDir, candidates, history, probes); err != nil {
			return ProbeReport{}, err
		}
	}
	result.ObservedQualifiedCount, quality.Measured = len(qualified), len(qualified)
	quality.MediaUnprobed = httpPassed - quality.MediaProbed
	result.UnprobedCount = len(candidates) - result.Probed
	slices.SortStableFunc(qualified, func(a, b bulkMeasurement) int {
		if tier := cmp.Compare(poolcontract.BulkWeight(tiers[candidates[b.index].name]), poolcontract.BulkWeight(tiers[candidates[a.index].name])); tier != 0 {
			return tier
		}
		if latency := compareBulkTTFB(a, b); latency != 0 {
			return latency
		}
		if rate := cmp.Compare(b.mbps, a.mbps); rate != 0 {
			return rate
		}
		return a.index - b.index
	})
	var members []string
	var selected []measurement
	for i, attempt := range qualified {
		name := candidates[attempt.index].name
		members = append(members, name)
		result.BulkTiers[name] = tiers[name]
		if request.Policy.QualifiedLimit == 0 || i < request.Policy.QualifiedLimit {
			selected = append(selected, attempt.http)
		}
	}
	quality.TTFB = summarizeTTFB(selected)
	return ProbeReport{Stages: []ProbeStage{{ID: StageYouTube, Qualified: members, Measurements: result}}}, nil
}

func compareBulkTTFB(a, b bulkMeasurement) int {
	return cmp.Compare(a.http.worstTTFB(), b.http.worstTTFB())
}

func recordBulkHTTP(quality *capability.BulkQuality, name string, attempt bulkMeasurement) {
	for _, observation := range []*httpObservation{attempt.http.cloudflare, attempt.http.youtube} {
		if observation == nil {
			continue
		}
		observation.Node = name
		quality.HTTPSAttempts++
		switch observation.Error {
		case "timeout":
			quality.HTTPTimeouts++
		case "transport_error":
			quality.TransportErrors++
		}
	}
	if attempt.http.youtube != nil {
		quality.YouTube.Probed++
		if attempt.http.youtube.Error == "" && attempt.http.youtube.HTTPStatus == http.StatusNoContent {
			quality.YouTube.Passed++
		}
	}
}
