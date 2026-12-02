package poolprepare

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"localclash/internal/poolcontract"
)

type offlineResponse struct {
	ttfbMS  int64
	timeout bool
}

type offlineOutcome struct {
	Attempts      int     `json:"attempts"`
	Timeouts      int     `json:"timeouts"`
	TimeoutRate   float64 `json:"timeout_rate"`
	P90MS         int64   `json:"p90_ms"`
	P90AtDeadline bool    `json:"p90_at_deadline"`
	SuccessP90MS  *int64  `json:"success_p90_ms,omitempty"`
}

// Evaluate held-out requests with equal requests per exit and the same deadline
// for both pools. Timed-out requests count in the denominator and occupy their
// deadline in the latency distribution. A censored P90 is a lower bound.
func evaluateOfflinePool(t *testing.T, members []string, heldOut map[string]map[string][]offlineResponse, endpoint string, deadlineMS int64) offlineOutcome {
	t.Helper()
	var elapsed, successful []int64
	var result offlineOutcome
	for _, name := range members {
		requests := heldOut[name][endpoint]
		if len(requests) == 0 {
			t.Fatalf("missing held-out %s observations for %s", endpoint, name)
		}
		for _, request := range requests {
			result.Attempts++
			if request.timeout || request.ttfbMS >= deadlineMS {
				result.Timeouts++
				elapsed = append(elapsed, deadlineMS)
				continue
			}
			elapsed = append(elapsed, request.ttfbMS)
			successful = append(successful, request.ttfbMS)
		}
	}
	slices.Sort(elapsed)
	result.TimeoutRate = float64(result.Timeouts) / float64(result.Attempts)
	result.P90MS = elapsed[(len(elapsed)*9+9)/10-1]
	result.P90AtDeadline = result.P90MS == deadlineMS
	if len(successful) > 0 {
		slices.Sort(successful)
		value := successful[(len(successful)*9+9)/10-1]
		result.SuccessP90MS = &value
	}
	return result
}

// Replay the production prefilter/selection with a common set of probe samples.
// The DoH baseline uses the previous admission ranking and the same 50-member
// limit. Neither policy sees the independent web/API observations during selection.
// These synthetic fixtures test the comparison method, not Internet performance.
func TestAutoRankingOfflineComparison(t *testing.T) {
	for _, scenario := range []string{"improvement", "no_transfer", "regression"} {
		for _, enhanced := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/enhanced=%t", scenario, enhanced), func(t *testing.T) {
				groups := []struct {
					name                               string
					count                              int
					doh, cloudflare, youtube, web, api int64
					timeouts                           int
				}{
					{"stable", 40, 20, 240, 200, 300, 250, 1},
					{"slow_web", 10, 5, 1500, 1200, 1600, 1400, 25},
					{"challenger", 25, 80, 100, 120, 150, 180, 0},
				}
				var proxies []map[string]any
				var names []string
				var original []measurement
				byName := make(map[string]measurement)
				heldOut := make(map[string]map[string][]offlineResponse)
				for _, group := range groups {
					for index := range group.count {
						name := fmt.Sprintf("%s-%02d", group.name, index)
						entry := measurement{index: len(names), worstDoH: time.Duration(group.doh) * time.Millisecond,
							cloudflare: &httpObservation{HTTPStatus: 204, TTFBNS: int64(time.Duration(group.cloudflare) * time.Millisecond)},
							youtube:    &httpObservation{HTTPStatus: 204, TTFBNS: int64(time.Duration(group.youtube) * time.Millisecond)},
						}
						if enhanced {
							entry.enhanced = &enhancedObservation{Checks: []networkObservation{{Probe: "fixture", Passed: true}}}
						}
						proxies = append(proxies, map[string]any{"name": name, "type": "ss", "server": name + ".invalid"})
						names = append(names, name)
						original = append(original, entry)
						byName[name] = entry
						heldOut[name] = make(map[string][]offlineResponse)
						for endpoint, responseMS := range map[string]int64{"web": group.web, "api": group.api} {
							timeouts := group.timeouts
							switch scenario {
							case "no_transfer":
								responseMS, timeouts = 400, 2
							case "regression":
								responseMS, timeouts = 200, 0
								if group.name == "challenger" {
									responseMS, timeouts = 1800, 30
								}
							}
							for request := range 100 {
								heldOut[name][endpoint] = append(heldOut[name][endpoint], offlineResponse{ttfbMS: responseMS, timeout: request < timeouts})
							}
						}
					}
				}
				input, err := poolcontract.NewInput(proxies)
				if err != nil {
					t.Fatal(err)
				}
				prober := func(_ context.Context, _ []map[string]any, candidates []autoCandidate, _ int, _ Options) (autoBatchResult, error) {
					var batch autoBatchResult
					for index, candidate := range candidates {
						entry := byName[candidate.name]
						entry.index = index
						batch.completed = append(batch.completed, entry)
					}
					return batch, nil
				}
				result, err := qualifyAutoWithProbe(t.Context(), input, names, Options{EnhancedFilter: enhanced}, prober)
				if err != nil || len(result.Qualified) != poolcontract.QualifiedLimit {
					t.Fatalf("selection = %+v, error = %v", result, err)
				}
				rankByDoH(original)
				var baseline []string
				for _, entry := range original[:poolcontract.QualifiedLimit] {
					baseline = append(baseline, names[entry.index])
				}
				comparison := result.AutoQuality.TTFB
				if comparison.Attempts != 2*len(names) || comparison.DoHSelected.Samples != 50 || comparison.Selected.Samples != 50 ||
					comparison.DoHSelected.P90MS != 1500 || comparison.Selected.P90MS != 240 {
					t.Fatalf("same-round comparison lost or mixed samples: %+v", comparison)
				}
				for _, endpoint := range []string{"web", "api"} {
					oldOutcome := evaluateOfflinePool(t, baseline, heldOut, endpoint, 2000)
					newOutcome := evaluateOfflinePool(t, result.Qualified, heldOut, endpoint, 2000)
					if oldOutcome.Attempts != 5000 || newOutcome.Attempts != oldOutcome.Attempts {
						t.Fatal("policies received unequal held-out request budgets")
					}
					switch scenario {
					case "improvement":
						if newOutcome.P90MS >= oldOutcome.P90MS || newOutcome.TimeoutRate >= oldOutcome.TimeoutRate {
							t.Fatalf("improvement fixture was not detected: old=%+v, new=%+v", oldOutcome, newOutcome)
						}
					case "no_transfer":
						if newOutcome.P90MS != oldOutcome.P90MS || newOutcome.TimeoutRate != oldOutcome.TimeoutRate {
							t.Fatalf("probe gains leaked into held-out scoring: old=%+v, new=%+v", oldOutcome, newOutcome)
						}
					case "regression":
						if newOutcome.P90MS <= oldOutcome.P90MS || newOutcome.TimeoutRate <= oldOutcome.TimeoutRate || !newOutcome.P90AtDeadline {
							t.Fatalf("regression/censored P90 was hidden: old=%+v, new=%+v", oldOutcome, newOutcome)
						}
					}
					report, err := json.Marshal(struct {
						Endpoint string         `json:"endpoint"`
						DoH      offlineOutcome `json:"doh"`
						TTFB     offlineOutcome `json:"ttfb"`
					}{endpoint, oldOutcome, newOutcome})
					if err != nil {
						t.Fatal(err)
					}
					t.Log(string(report))
				}
			})
		}
	}
}

func TestAutoExplorationOfflineRevisitsStaleUnknownAndFailedExits(t *testing.T) {
	var names []string
	var proxies []map[string]any
	for index := range 80 {
		name := fmt.Sprintf("exit-%02d", index)
		names = append(names, name)
		proxies = append(proxies, map[string]any{"name": name, "type": "ss", "server": name + ".invalid"})
	}
	input, err := poolcontract.NewInput(proxies)
	if err != nil {
		t.Fatal(err)
	}
	candidates, _, _, err := autoCandidates(proxies, names, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	history := make(map[string]autoObservation)
	for index, candidate := range candidates {
		observation := autoObservation{WorstDoHNS: int64(time.Duration(index+1) * time.Millisecond)}
		if index < 50 {
			observation.WorstTTFBNS = int64(500 * time.Millisecond)
			observation.LastProbedAt = time.Now().UTC().Add(-time.Hour)
		} else if index < 70 {
			observation.ConsecutiveFailures = 2
			observation.LastProbedAt = time.Now().UTC().Add(-24 * time.Hour)
		}
		history[candidate.fingerprint] = observation
	}
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Dir(autoHistoryPath(dir)), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeAutoHistory(dir, candidates, history); err != nil {
		t.Fatal(err)
	}
	seen := make(map[string]bool)
	for round := range 8 {
		var failedProbes int
		prober := func(ctx context.Context, _ []map[string]any, candidates []autoCandidate, needed int, opts Options) (autoBatchResult, error) {
			return runAutoProbes(ctx, len(candidates), opts.Concurrency, needed, func(_ context.Context, index int) measurement {
				name := candidates[index].name
				seen[name] = true
				if name == "exit-79" {
					failedProbes++
					return measurement{cloudflare: &httpObservation{Error: "timeout"}}
				}
				ttfb := 500 * time.Millisecond
				if name >= "exit-50" {
					ttfb = 100 * time.Millisecond
				}
				return measurement{worstDoH: time.Millisecond,
					cloudflare: &httpObservation{HTTPStatus: 204, TTFBNS: int64(ttfb)},
					youtube:    &httpObservation{HTTPStatus: 204, TTFBNS: int64(ttfb)},
				}
			}), nil
		}
		result, err := qualifyAutoWithProbe(t.Context(), input, names, Options{RuntimeDir: dir, Concurrency: 1}, prober)
		if err != nil || len(result.Qualified) != 50 || slices.Contains(result.Qualified, "exit-79") ||
			result.Probed < 50 || result.Probed > 51 || result.AutoQuality.ExploredCount != result.Probed/5 {
			t.Fatalf("round %d lost the qualification target or admitted a failed exploration: %+v, %v", round, result, err)
		}
		if quality := result.AutoQuality.TTFB; quality.Attempts != 100+failedProbes || quality.Timeouts != failedProbes || quality.TransportErrors != 0 {
			t.Fatalf("rejected probe attempts disappeared from timeout statistics: %+v", quality)
		}
		if round == 2 {
			for _, name := range names[50:] {
				if !seen[name] {
					t.Fatalf("stale/unknown/failed exit %s remained unprobed after three rounds", name)
				}
			}
		}
	}
	if len(seen) != len(names) {
		t.Fatalf("only %d/%d distinct exits were revisited", len(seen), len(names))
	}
	saved, err := readAutoHistory(dir)
	if err != nil || saved[candidates[79].fingerprint].LastProbedAt.IsZero() || saved[candidates[79].fingerprint].ConsecutiveFailures == 0 ||
		saved[candidates[50].fingerprint].ConsecutiveFailures != 0 || saved[candidates[50].fingerprint].WorstTTFBNS != int64(100*time.Millisecond) {
		t.Fatalf("probe age or recovery was not persisted: %+v, %v", saved, err)
	}
	t.Logf("revisited %d/%d exits over 8 rounds, including recovered and still-failing exits", len(seen), len(names))
}

func TestOfflineComparisonRetainsTimeoutsWhenAllRequestsFail(t *testing.T) {
	heldOut := map[string]map[string][]offlineResponse{"exit": {"web": {{timeout: true}, {ttfbMS: 2500}}}}
	got := evaluateOfflinePool(t, []string{"exit"}, heldOut, "web", 2000)
	if got.Attempts != 2 || got.Timeouts != 2 || got.TimeoutRate != 1 || got.P90MS != 2000 || !got.P90AtDeadline || got.SuccessP90MS != nil {
		t.Fatalf("total failure was hidden by dropping timed-out samples: %+v", got)
	}
}
