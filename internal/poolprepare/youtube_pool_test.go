package poolprepare

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptrace"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"localclash/internal/capability"
	"localclash/internal/poolcontract"
	"localclash/internal/proxyprobe"
)

func bulkOfflineInput(t *testing.T, size int, aliases bool) (poolcontract.Input, []string) {
	t.Helper()
	var proxies []map[string]any
	var names []string
	for i := range size {
		name := fmt.Sprintf("exit-%04d", i)
		server := name + ".invalid"
		if aliases {
			server = "shared.invalid"
		}
		names = append(names, name)
		proxies = append(proxies, map[string]any{"name": name, "type": "http", "server": server})
	}
	input, err := poolcontract.NewInput(proxies)
	if err != nil {
		t.Fatal(err)
	}
	return input, names
}

func bulkOfflineHTTP(index int, ttfb time.Duration) bulkMeasurement {
	return bulkMeasurement{index: index,
		http: measurement{cloudflare: &httpObservation{HTTPStatus: 204, TTFBNS: int64(ttfb)},
			youtube: &httpObservation{HTTPStatus: 204, TTFBNS: int64(ttfb)}}}
}

func bulkOfflineMedia(ctx context.Context, _ []map[string]any, _ []autoCandidate, heads []bulkMeasurement, needed int, _ Options) ([]bulkMeasurement, error) {
	return measureBulkMediaBatch(ctx, heads, needed, func(context.Context, int) (float64, string) { return 30, "" }), nil
}

func bulkOfflineHTTPBatch(ctx context.Context, _ []map[string]any, candidates []autoCandidate, needed int, _ Options) ([]bulkMeasurement, error) {
	return measureBulkHTTPBatch(ctx, len(candidates), 1, needed, func(_ context.Context, index int) measurement {
		return bulkOfflineHTTP(index, time.Millisecond).http
	}), nil
}

func bulkOfflineMediaRates(rate func(string) (float64, string)) func(context.Context, []map[string]any, []autoCandidate, []bulkMeasurement, int, Options) ([]bulkMeasurement, error) {
	return func(ctx context.Context, _ []map[string]any, candidates []autoCandidate, heads []bulkMeasurement, needed int, _ Options) ([]bulkMeasurement, error) {
		return measureBulkMediaBatch(ctx, heads, needed, func(_ context.Context, index int) (float64, string) {
			return rate(candidates[index].name)
		}), nil
	}
}

func TestBulkColdAndWarmSampleCompleteGlobalTenPercent(t *testing.T) {
	const size = 2426
	input, names := bulkOfflineInput(t, size, false)
	opts := Options{RuntimeDir: t.TempDir(), EnhancedFilter: true}
	definition, _ := definitionFor(poolcontract.BulkCapability, opts)
	var queried []string
	definition.Prefilter = bulkPrefilter{
		media: bulkOfflineMedia,
		geography: func(_ context.Context, _ []map[string]any, candidates []autoCandidate, _ map[string]autoObservation, _ Options) (autoGeoResult, error) {
			geo := autoGeoResult{locations: make(map[string]autoGeography)}
			for i, candidate := range candidates {
				geo.locations[candidate.fingerprint] = autoGeography{Country: "US", Known: true, DistanceKM: float64(size - i)}
			}
			return geo, nil
		},
		probe: func(_ context.Context, _ []map[string]any, candidates []autoCandidate, _ int, _ Options) ([]bulkMeasurement, error) {
			var measured []bulkMeasurement
			for i, candidate := range candidates {
				queried = append(queried, candidate.name)
				var identity int
				if _, err := fmt.Sscanf(candidate.name, "exit-%04d", &identity); err != nil {
					t.Fatal(err)
				}
				measured = append(measured, bulkOfflineHTTP(i, time.Duration(identity+1)*time.Millisecond))
			}
			return measured, nil
		},
	}
	for round := range 2 {
		queried = nil
		result, err := runPrefilter(t.Context(), ProbeRequest{Input: input, Names: names, Options: opts}, definition)
		if err != nil {
			t.Fatal(err)
		}
		quality := result.BulkQuality
		if result.Probed != 243 || result.ObservedQualifiedCount != 50 || result.QualifiedCount != 50 || quality.MediaProbed != 50 || quality.MediaUnprobed != 193 || result.UnavailableCount != 0 ||
			quality.Sampling.Universe != size || quality.Sampling.MinimumProbes != 243 || len(quality.Sampling.Probes) != 243 || quality.TTFB.Samples != 50 {
			t.Fatalf("sample or fresh admission contract failed: %+v", result)
		}
		if round == 0 {
			if quality.Sampling.Strategy != "geo_cold_start" || quality.ExploredCount != 0 || queried[0] != names[size-1] || queried[242] != names[size-243] {
				t.Fatal("cold start lost the complete distance-ordered prefix")
			}
		} else if quality.Sampling.Strategy != "local_history_geo_rotation" || quality.HistoryMatches != 243 || quality.ExploredCount != 48 || quality.MediaExploredCount != 10 ||
			queried[0] != names[size-243] || queried[4] != names[size-244] {
			t.Fatal("warm local history or fifth-slot oldest rotation failed")
		}
		want := names[size-243 : size-193]
		if round == 1 {
			want = append(slices.Clone(names[size-243:size-203]), names[size-291:size-281]...)
		}
		if !slices.Equal(result.Qualified, want) {
			t.Fatal("fresh throughput peers were not ordered by TTFB, or a one-off rate displaced a stable tier")
		}
		data, err := os.ReadFile(bulkProbeEvidencePath(opts.RuntimeDir))
		if err != nil {
			t.Fatal(err)
		}
		var evidence autoProbeEvidence
		if err := json.Unmarshal(data, &evidence); err != nil || evidence.Phase != "qualification" || evidence.InputRevision != input.Revision || evidence.Result.SnapshotPath != "" ||
			!slices.Equal(evidence.Result.Qualified, result.Qualified) || len(evidence.Result.BulkQuality.Sampling.Probes) != 243 {
			t.Fatalf("qualification evidence lost or claimed publication: %v", err)
		}
	}
	if _, err := os.Stat(autoHistoryPath(opts.RuntimeDir)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("bulk history polluted automatic-pool history")
	}
}

func TestBulkEvidencePersistsMediaStepDiagnostics(t *testing.T) {
	input, names := bulkOfflineInput(t, 9, false)
	opts := Options{RuntimeDir: t.TempDir(), EnhancedFilter: true}
	definition, _ := definitionFor(poolcontract.BulkCapability, opts)
	definition.Prefilter = bulkPrefilter{geography: testAutoGeography, probe: bulkOfflineHTTPBatch,
		media: func(ctx context.Context, _ []map[string]any, _ []autoCandidate, heads []bulkMeasurement, needed int, _ Options) ([]bulkMeasurement, error) {
			measured := measureBulkMediaBatch(ctx, heads, needed, func(_ context.Context, index int) (float64, string) {
				if index == 0 {
					return 0, "resolve"
				}
				return 30, ""
			})
			for index := range measured {
				measured[index].mediaSteps = []capability.MediaProbeStep{{Stage: "watch", Outcome: "ok", DurationMS: int64(index + 1)}}
				if index == 0 {
					measured[index].mediaSteps[0].Outcome, measured[index].mediaSteps[0].Error = "error", "timeout"
				}
			}
			return measured, nil
		}}
	if _, err := runPrefilter(t.Context(), ProbeRequest{Input: input, Names: names, Options: opts}, definition); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(bulkProbeEvidencePath(opts.RuntimeDir))
	if err != nil {
		t.Fatal(err)
	}
	var evidence autoProbeEvidence
	if err := json.Unmarshal(data, &evidence); err != nil {
		t.Fatal(err)
	}
	probes := evidence.Result.BulkQuality.Sampling.Probes
	if len(probes) != 9 || evidence.Result.QualifiedCount != 8 || len(probes[0].MediaSteps) != 1 || probes[0].MediaSteps[0].Error != "timeout" || probes[0].Qualified {
		t.Fatalf("failed-exit diagnostics were not preserved: %+v", probes)
	}
	for index, probe := range probes[1:] {
		if !probe.Qualified || len(probe.MediaSteps) != 1 || probe.MediaSteps[0].DurationMS != int64(index+2) {
			t.Fatalf("media diagnostics attached to the wrong exit: %+v", probe)
		}
	}
}

func TestBulkSampleFloorAliasesAndContinuation(t *testing.T) {
	for _, tc := range []struct {
		size, rejected, wantProbed, wantMembers int
		aliases                                 bool
	}{{12, 0, 12, 12, false}, {60, 0, 50, 50, true}, {501, 0, 51, 50, false}, {700, 100, 150, 50, false},
		{proxyprobe.BatchSize*10 + 1, 0, proxyprobe.BatchSize + 1, 50, false}} {
		t.Run(fmt.Sprintf("%d/%d", tc.size, tc.rejected), func(t *testing.T) {
			input, names := bulkOfflineInput(t, tc.size, tc.aliases)
			definition, _ := definitionFor(poolcontract.BulkCapability, Options{EnhancedFilter: true})
			httpSeen := 0
			minimum := min(tc.size, max(50, (tc.size+9)/10))
			definition.Prefilter = bulkPrefilter{geography: testAutoGeography,
				probe: func(ctx context.Context, proxies []map[string]any, candidates []autoCandidate, needed int, opts Options) ([]bulkMeasurement, error) {
					heads, err := bulkOfflineHTTPBatch(ctx, proxies, candidates, needed, opts)
					httpSeen += len(heads)
					return heads, err
				},
				media: bulkOfflineMediaRates(func(name string) (float64, string) {
					if httpSeen < minimum {
						t.Fatal("media started before the complete minimum HTTP sample")
					}
					if slices.Index(names, name) < tc.rejected {
						return 0, "resolve"
					}
					return 30, ""
				})}
			result, err := runPrefilter(t.Context(), ProbeRequest{Input: input, Names: names, Options: Options{EnhancedFilter: true}}, definition)
			if err != nil || result.Probed != tc.wantProbed || result.QualifiedCount != tc.wantMembers || result.DeduplicatedCount != 0 ||
				result.BulkQuality.Sampling.Universe != tc.size || result.BulkQuality.Sampling.MinimumProbes != minimum ||
				result.BulkQuality.MediaProbed != tc.rejected+tc.wantMembers {
				t.Fatalf("alias denominator, sample, media stopping or continued search changed: %+v, %v", result, err)
			}
		})
	}
}

func TestBulkLegacyRatesDoNotQualifyFailedCurrentProbes(t *testing.T) {
	for _, fresh := range []int{7, 8, 50} {
		t.Run(fmt.Sprint(fresh), func(t *testing.T) {
			input, names := bulkOfflineInput(t, 75, false)
			dir := t.TempDir()
			pool, _ := poolcontract.Lookup(poolcontract.BulkCapability)
			legacy := filepath.Join(filepath.Dir(filepath.Join(dir, pool.Path(input.Revision))), "youtube-throughput-v1.json")
			old := make(map[string]bulkObservation)
			for _, name := range names {
				old[name] = bulkObservation{Mbps: 30, PreviousMbps: 28, Checked: time.Now().Add(-time.Hour)}
			}
			data, _ := json.Marshal(old)
			if err := os.MkdirAll(filepath.Dir(legacy), 0700); err != nil {
				t.Fatal(err)
			}
			if err := poolcontract.WriteFile(legacy, data); err != nil {
				t.Fatal(err)
			}
			opts := Options{RuntimeDir: dir, EnhancedFilter: true}
			definition, _ := definitionFor(poolcontract.BulkCapability, opts)
			definition.Prefilter = bulkPrefilter{geography: testAutoGeography, probe: bulkOfflineHTTPBatch,
				media: bulkOfflineMediaRates(func(name string) (float64, string) {
					if slices.Index(names, name) >= fresh {
						return 0, "resolve"
					}
					return 30, ""
				})}
			result, err := runPrefilter(t.Context(), ProbeRequest{Input: input, Names: names, Options: opts}, definition)
			if err != nil {
				t.Fatal(err)
			}
			want := names[:fresh]
			if fresh < 8 {
				want = names
			}
			if !slices.Equal(result.Qualified, want) || result.ObservedQualifiedCount != fresh || result.BulkQuality.Measured != fresh ||
				result.BulkQuality.HistoryMatches != 0 || result.BulkQuality.UsedAllFallback != (fresh < 8) {
				t.Fatalf("legacy rates became current admission or activated warm TTFB ranking: %+v", result)
			}
			if fresh >= 8 && result.RetainedCount != 0 {
				t.Fatal("old throughput records were retained as fresh members")
			}
			_, published, err := poolcontract.ResultProviderData(pool, input, result)
			if err != nil || len(published) != len(want) || published[0] != "YT/4K-stable "+names[0] {
				t.Fatalf("fresh repeated throughput tier did not reach provider: %v, %v", published, err)
			}
		})
	}
}

func TestBulkHTTPGateAndSerialMedia(t *testing.T) {
	var heads, videos, active atomic.Int32
	var mediaOrder []int
	input, names := bulkOfflineInput(t, 5, false)
	definition, _ := definitionFor(poolcontract.BulkCapability, Options{})
	definition.Prefilter = bulkPrefilter{geography: testAutoGeography,
		probe: func(ctx context.Context, _ []map[string]any, candidates []autoCandidate, _ int, _ Options) ([]bulkMeasurement, error) {
			return measureBulkHTTPBatch(ctx, len(candidates), 4, 0, func(_ context.Context, index int) measurement {
				head := bulkOfflineHTTP(index, time.Millisecond).http
				switch index {
				case 1:
					head.youtube.HTTPStatus = 403
				case 2:
					head.cloudflare.Error = "timeout"
				case 3:
					head.youtube.TTFBNS = 0
				}
				heads.Add(1)
				return head
			}), nil
		},
		media: func(ctx context.Context, _ []map[string]any, candidates []autoCandidate, attempts []bulkMeasurement, needed int, _ Options) ([]bulkMeasurement, error) {
			return measureBulkMediaBatch(ctx, attempts, needed, func(_ context.Context, index int) (float64, string) {
				if heads.Load() != 5 || active.Add(1) != 1 {
					t.Error("media overlapped the TTFB phase")
				}
				defer active.Add(-1)
				original := slices.Index(names, candidates[index].name)
				if original != 0 && original != 4 {
					t.Error("an HTTP failure reached video probing")
				}
				videos.Add(1)
				mediaOrder = append(mediaOrder, original)
				return 25, ""
			}), nil
		}}
	result, err := runPrefilter(t.Context(), ProbeRequest{Input: input, Names: names, Options: Options{EnhancedFilter: true}}, definition)
	if err != nil || result.Probed != 5 || videos.Load() != 2 || result.ObservedQualifiedCount != 2 || result.UnavailableCount != 3 ||
		!slices.Equal(mediaOrder, []int{0, 4}) {
		t.Fatalf("incomplete combined sample: %+v, %v", result, err)
	}
}

func TestMeasureBulkHTTPUsesBothHTTPSFirstBytes(t *testing.T) {
	var paths []string
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		paths = append(paths, req.URL.Host)
		if req.Method != http.MethodHead {
			t.Fatal("bulk first-byte probe was not HEAD")
		}
		httptrace.ContextClientTrace(req.Context()).GotFirstResponseByte()
		return &http.Response{StatusCode: 204, Body: http.NoBody}, nil
	})}
	attempt := bulkMeasurement{http: measureBulkHTTP(t.Context(), client)}
	if !attempt.httpQualified() || attempt.http.worstTTFB() <= 0 || !slices.Equal(paths, []string{"cp.cloudflare.com", "www.youtube.com"}) {
		t.Fatalf("HTTP gate and TTFB measurement diverged: %+v / %v", attempt, paths)
	}
}

func TestBulkPrerequisiteFailuresPreservePublishedEvidence(t *testing.T) {
	input, names := bulkOfflineInput(t, 1, false)
	dir := t.TempDir()
	original := []byte("previous qualification evidence")
	if err := os.MkdirAll(filepath.Dir(bulkProbeEvidencePath(dir)), 0700); err != nil {
		t.Fatal(err)
	}
	if err := poolcontract.WriteFile(bulkProbeEvidencePath(dir), original); err != nil {
		t.Fatal(err)
	}
	opts := Options{RuntimeDir: dir, EnhancedFilter: true}
	definition, _ := definitionFor(poolcontract.BulkCapability, opts)
	cause := errors.New("WAN country unavailable")
	definition.Prefilter = bulkPrefilter{geography: func(context.Context, []map[string]any, []autoCandidate, map[string]autoObservation, Options) (autoGeoResult, error) {
		return autoGeoResult{}, cause
	}, probe: func(context.Context, []map[string]any, []autoCandidate, int, Options) ([]bulkMeasurement, error) {
		t.Fatal("missing GEO prerequisite silently became a different ordering")
		return nil, nil
	}}
	_, err := runPrefilter(t.Context(), ProbeRequest{Input: input, Names: names, Options: opts}, definition)
	data, _ := os.ReadFile(bulkProbeEvidencePath(dir))
	if !errors.Is(err, cause) || string(data) != string(original) {
		t.Fatalf("GEO failure damaged prior evidence: %v", err)
	}
	if err := poolcontract.WriteFile(bulkHistoryPath(dir), []byte(`{"version":99,"nodes":{}}`)); err != nil {
		t.Fatal(err)
	}
	_, err = runPrefilter(t.Context(), ProbeRequest{Input: input, Names: names, Options: opts}, definition)
	data, _ = os.ReadFile(bulkProbeEvidencePath(dir))
	if err == nil || string(data) != string(original) {
		t.Fatalf("invalid persistent history became a successful cold start: %v", err)
	}
}

func TestBulkHistoryFollowsDefinitionsAndDialerChanges(t *testing.T) {
	dir := t.TempDir()
	proxies := []map[string]any{
		{"name": "relay", "type": "http", "server": "old-relay.invalid"},
		{"name": "exit", "type": "http", "server": "exit.invalid", "dialer-proxy": "relay"},
	}
	candidates, err := autoPoolCandidates(proxies, []string{"exit"})
	if err != nil {
		t.Fatal(err)
	}
	fingerprint := candidates[0].fingerprint
	old := bulkObservation{Mbps: 30, PreviousMbps: 28,
		Probe: autoObservation{LastProbedAt: time.Now().Add(-time.Hour), WorstTTFBNS: 100}}
	if err := writeBulkHistory(dir, candidates, map[string]bulkObservation{fingerprint: old}, nil); err != nil {
		t.Fatal(err)
	}
	proxies[1]["name"] = "renamed"
	renamed, err := autoPoolCandidates(proxies, []string{"renamed"})
	if err != nil || renamed[0].fingerprint != fingerprint {
		t.Fatalf("a name-only revision lost matching local history: %v", err)
	}
	history, err := readBulkHistory(dir, "different-revision", renamed)
	if err != nil || history[fingerprint].Mbps != 30 || history[fingerprint].Probe.WorstTTFBNS != 100 {
		t.Fatalf("stable throughput and first-byte priors did not survive refresh: %v", err)
	}
	proxies[0]["server"] = "changed-relay.invalid"
	changed, err := autoPoolCandidates(proxies, []string{"renamed"})
	if err != nil || changed[0].fingerprint == fingerprint || localAutoHistory(history[changed[0].fingerprint].Probe, time.Now()) {
		t.Fatalf("changed dialer inherited an unrelated throughput/latency prior: %v", err)
	}
}

func TestBulkWarmCandidatesPreferSustainedTierBeforeTTFB(t *testing.T) {
	input, names := bulkOfflineInput(t, 60, false)
	candidates, err := autoPoolCandidates(input.Proxies, names)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	history := map[string]bulkObservation{
		candidates[0].fingerprint: {Mbps: 8, PreviousMbps: 8, Probe: autoObservation{WorstTTFBNS: 1, LastProbedAt: time.Now().Add(-time.Hour)}},
		candidates[1].fingerprint: {Mbps: 30, PreviousMbps: 30, Probe: autoObservation{WorstTTFBNS: 100, LastProbedAt: time.Now().Add(-time.Hour)}},
	}
	if err := writeBulkHistory(dir, candidates, history, nil); err != nil {
		t.Fatal(err)
	}
	definition, _ := definitionFor(poolcontract.BulkCapability, Options{})
	var queried []string
	definition.Prefilter = bulkPrefilter{geography: testAutoGeography, media: bulkOfflineMedia,
		probe: func(_ context.Context, _ []map[string]any, batch []autoCandidate, _ int, _ Options) ([]bulkMeasurement, error) {
			var attempts []bulkMeasurement
			for i, candidate := range batch {
				queried = append(queried, candidate.name)
				attempts = append(attempts, bulkOfflineHTTP(i, time.Millisecond))
			}
			return attempts, nil
		}}
	_, err = runPrefilter(t.Context(), ProbeRequest{Input: input, Names: names, Options: Options{RuntimeDir: dir, EnhancedFilter: true}}, definition)
	if err != nil || queried[0] != names[1] || queried[1] != names[0] || queried[4] != names[4] {
		t.Fatalf("known throughput was replaced by first-byte-only priority or oldest exploration was lost: %v, %v", queried, err)
	}
}

func TestBulkSharesOnlyMissingLocalEgressFacts(t *testing.T) {
	input, names := bulkOfflineInput(t, 3, false)
	candidates, err := autoPoolCandidates(input.Proxies, names)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Dir(autoHistoryPath(dir)), 0700); err != nil {
		t.Fatal(err)
	}
	checked := time.Now().UTC().Add(-time.Hour)
	auto := map[string]autoObservation{}
	for _, candidate := range candidates {
		auto[candidate.fingerprint] = autoObservation{EgressIP: "192.0.2.1", EgressProbedAt: checked,
			WorstTTFBNS: 1, LastProbedAt: checked, ConsecutiveFailures: 4}
	}
	if err := writeAutoHistory(dir, candidates, auto); err != nil {
		t.Fatal(err)
	}
	original, _ := os.ReadFile(autoHistoryPath(dir))
	probes := map[string]autoObservation{candidates[0].fingerprint: {EgressIP: "192.0.2.2", EgressProbedAt: checked.Add(-time.Minute)}}
	reused, err := reuseBulkGeography(dir, candidates, probes)
	if err != nil || reused != 2 || probes[candidates[0].fingerprint].EgressIP != "192.0.2.2" {
		t.Fatalf("existing bulk GEO was overwritten or shared egresses were missed: %d, %v", reused, err)
	}
	for _, candidate := range candidates[1:] {
		probe := probes[candidate.fingerprint]
		if probe.EgressIP != "192.0.2.1" || !probe.EgressProbedAt.Equal(checked) || !probe.LastProbedAt.IsZero() || probe.WorstTTFBNS != 0 || probe.ConsecutiveFailures != 0 {
			t.Fatal("another pool's qualification contaminated local bulk priors")
		}
	}
	if mode, _, matches := orderAutomaticCandidates(candidates, probes, nil, time.Now()); mode != "geo_cold_start" || matches != 0 {
		t.Fatal("shared IP facts falsely activated warm qualification")
	}
	current, _ := os.ReadFile(autoHistoryPath(dir))
	if string(current) != string(original) {
		t.Fatal("sharing GEO mutated the automatic pool's history")
	}
}

func TestBulkMediaFailureDoesNotPublishHTTPOnlyQualification(t *testing.T) {
	input, names := bulkOfflineInput(t, 60, false)
	dir := t.TempDir()
	path := bulkProbeEvidencePath(dir)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	original := []byte("previous completed qualification")
	if err := poolcontract.WriteFile(path, original); err != nil {
		t.Fatal(err)
	}
	cause := errors.New("isolated media core failed")
	definition, _ := definitionFor(poolcontract.BulkCapability, Options{})
	definition.Prefilter = bulkPrefilter{geography: testAutoGeography, probe: bulkOfflineHTTPBatch,
		media: func(context.Context, []map[string]any, []autoCandidate, []bulkMeasurement, int, Options) ([]bulkMeasurement, error) {
			return nil, cause
		}}
	result, err := runPrefilter(t.Context(), ProbeRequest{Input: input, Names: names, Options: Options{RuntimeDir: dir, EnhancedFilter: true}}, definition)
	current, _ := os.ReadFile(path)
	if !errors.Is(err, cause) || result.Selection != nil || len(result.Qualified) != 0 || string(current) != string(original) {
		t.Fatalf("successful HTTP stage hid the failed media stage: %+v, %v", result, err)
	}
}
