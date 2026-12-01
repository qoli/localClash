package poolprepare

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"time"

	"localclash/internal/capability"
	"localclash/internal/poolcontract"
	"localclash/internal/proxyprobe"
)

// YouTube's recommended sustained rates for HD and 4K, in decimal Mbps.
const bulkHDMbps = 5
const bulk4KMbps = 20

// Preserve the existing cold measurement budget (180 MiB), independently of
// the admission floor. This is a sampling budget, not a pool membership limit.
const bulkBootstrapProbeCount = 30

// History belongs to a subscription revision, including its dialer definitions.
type bulkObservation struct {
	Checked      time.Time `json:"checked"`
	Mbps         float64   `json:"mbps"`
	PreviousMbps float64   `json:"previous_mbps,omitempty"`
}

func (o bulkObservation) tier() string {
	switch {
	case min(o.Mbps, o.PreviousMbps) >= bulk4KMbps:
		return "4K-stable"
	case min(o.Mbps, o.PreviousMbps) >= bulkHDMbps:
		return "HD-stable"
	case o.Mbps >= bulk4KMbps:
		return "4K"
	case o.Mbps >= bulkHDMbps:
		return "HD"
	default:
		return "reserve"
	}
}

// Subsequent rounds sample a member and a challenger serially, including when
// too few exits ever meet the HD floor.
// This avoids repeating a 180 MiB bootstrap on every short scheduler interval.
func bulkCandidates(candidates []autoCandidate, history map[string]bulkObservation) []autoCandidate {
	ordered := slices.Clone(candidates)
	sort.SliceStable(ordered, func(i, j int) bool { return history[ordered[i].name].Checked.Before(history[ordered[j].name].Checked) })
	var members, others []autoCandidate
	for _, c := range ordered {
		if history[c.name].Mbps >= bulkHDMbps {
			members = append(members, c)
		} else {
			others = append(others, c)
		}
	}
	if len(history) == 0 {
		return ordered[:min(len(ordered), bulkBootstrapProbeCount)]
	}
	var next []autoCandidate
	if len(members) > 0 {
		next = append(next, members[0])
	}
	next = append(next, others[:min(len(others), 2-len(next))]...)
	return next
}

type bulkPrefilter struct{}

func (bulkPrefilter) Probe(ctx context.Context, request ProbeRequest) (ProbeReport, error) {
	input, names, opts := request.Input, request.Names, request.Options
	result := capability.Result{Profile: poolcontract.BulkCapability, Candidates: len(names), BulkQuality: &capability.BulkQuality{}, BulkTiers: map[string]string{}}
	if !opts.EnhancedFilter {
		result.UnprobedCount = len(names)
		return ProbeReport{Stages: []ProbeStage{{ID: StageYouTube, Measurements: result}}}, nil
	}
	pool, _ := poolcontract.Lookup(poolcontract.BulkCapability)
	dir := filepath.Dir(filepath.Join(opts.RuntimeDir, pool.Path(input.Revision)))
	path := filepath.Join(dir, "youtube-throughput-v1.json")
	history := map[string]bulkObservation{}
	data, err := os.ReadFile(path)
	if err == nil {
		if err := json.Unmarshal(data, &history); err != nil {
			return ProbeReport{}, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return ProbeReport{}, err
	}
	if history == nil {
		history = map[string]bulkObservation{}
	}
	candidates, _, _, err := autoCandidates(input.Proxies, names, nil, nil)
	if err != nil {
		return ProbeReport{}, err
	}
	result.DeduplicatedCount = len(names) - len(candidates)
	qualified := 0
	for _, candidate := range candidates {
		if history[candidate.name].Mbps >= bulkHDMbps {
			qualified++
		}
	}
	batch := bulkCandidates(candidates, history)
	if len(batch) > 0 {
		testNames := make([]string, len(batch))
		for i, c := range batch {
			testNames[i] = c.name
		}
		session, err := proxyprobe.Start(ctx, proxyprobe.RequiredDefinitions(input.Proxies, testNames), testNames, proxyprobe.Options{CorePath: opts.CorePath, RuntimeParent: opts.ProbeDir, RuntimePrefix: "youtube-bulk-"})
		if err != nil {
			return ProbeReport{}, err
		}
		defer session.Close()
		for i, name := range testNames {
			if err := ctx.Err(); err != nil {
				return ProbeReport{}, err
			}
			client, err := session.HTTPClient(i, 20*time.Second, true)
			if err != nil {
				return ProbeReport{}, err
			}
			rate, stage := measureBulkVideo(ctx, client)
			client.CloseIdleConnections()
			current := history[name]
			wasQualified := current.Mbps >= bulkHDMbps
			current.Checked = time.Now().UTC()
			switch stage {
			case "resolve":
				result.BulkQuality.ResolveFailures++
				// Failure to obtain a media URL provides no bandwidth evidence.
			case "range":
				result.BulkQuality.RangeFailures++
				current.Mbps, current.PreviousMbps = 0, 0
			default:
				current.PreviousMbps, current.Mbps = current.Mbps, rate
				if rate >= bulkHDMbps {
					result.ObservedQualifiedCount++
				} else {
					result.BulkQuality.BelowTarget++
				}
			}
			history[name] = current
			result.Probed++
			if wasQualified {
				qualified--
			}
			if current.Mbps >= bulkHDMbps {
				qualified++
			}
			if request.Policy.QualifiedLimit > 0 && qualified >= max(request.Policy.QualifiedLimit, request.Policy.Minimum) {
				break
			}
		}
		if err := ctx.Err(); err != nil {
			return ProbeReport{}, err
		}
		if err := session.Err(); err != nil {
			return ProbeReport{}, err
		}
		if err := os.MkdirAll(dir, 0700); err != nil {
			return ProbeReport{}, err
		}
		data, err := json.Marshal(history)
		if err != nil {
			return ProbeReport{}, err
		}
		if err := poolcontract.WriteFile(path, data); err != nil {
			return ProbeReport{}, err
		}
	}
	result.UnprobedCount = len(candidates) - result.Probed
	result.UnavailableCount = result.Probed - result.ObservedQualifiedCount
	return bulkProbeReport(result, candidates, history), nil
}

func bulkProbeReport(result capability.Result, candidates []autoCandidate, history map[string]bulkObservation) ProbeReport {
	result.BulkTiers = map[string]string{}
	var qualified []string
	for _, c := range candidates {
		o := history[c.name]
		if o.Mbps >= bulkHDMbps {
			qualified = append(qualified, c.name)
			result.BulkTiers[c.name] = o.tier()
		}
	}
	sort.SliceStable(qualified, func(i, j int) bool {
		a, b := qualified[i], qualified[j]
		wa, wb := poolcontract.BulkWeight(result.BulkTiers[a]), poolcontract.BulkWeight(result.BulkTiers[b])
		if wa != wb {
			return wa > wb
		}
		return history[a].Mbps > history[b].Mbps
	})
	result.BulkQuality.Measured = len(qualified)
	result.RetainedCount = len(qualified) - result.ObservedQualifiedCount
	return ProbeReport{Stages: []ProbeStage{{ID: StageYouTube, Qualified: qualified, Measurements: result}}}
}
