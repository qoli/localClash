package poolprepare

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"localclash/internal/poolcontract"
)

func TestAutoGeoColdStartThenLocalHistoryRotationCompletesTenPercent(t *testing.T) {
	const size = 2426
	var proxies []map[string]any
	var names []string
	for i := range size {
		name := fmt.Sprintf("exit-%04d", i)
		names = append(names, name)
		proxies = append(proxies, map[string]any{"name": name, "type": "ss", "server": name + ".invalid"})
	}
	input, err := poolcontract.NewInput(proxies)
	if err != nil {
		t.Fatal(err)
	}
	opts := Options{RuntimeDir: t.TempDir()}
	if err := os.MkdirAll(filepath.Dir(autoHistoryPath(opts.RuntimeDir)), 0700); err != nil {
		t.Fatal(err)
	}
	definition, _ := definitionFor(poolcontract.AutoCapability, opts)
	var dispatched []string
	definition.Prefilter = autoPrefilter{
		geography: func(_ context.Context, _ []map[string]any, candidates []autoCandidate, _ map[string]autoObservation, _ Options) (autoGeoResult, error) {
			locations := make(map[string]autoGeography)
			for i, candidate := range candidates {
				locations[candidate.fingerprint] = autoGeography{Country: "US", Known: true, DistanceKM: float64(size - i)}
			}
			return autoGeoResult{locations: locations}, nil
		},
		probe: func(_ context.Context, _ []map[string]any, candidates []autoCandidate, needed int, _ Options) (autoBatchResult, error) {
			if needed != 0 || len(candidates) != 243 {
				t.Fatalf("sample stopped at qualification target: needed=%d size=%d", needed, len(candidates))
			}
			var measured autoBatchResult
			for i, candidate := range candidates {
				dispatched = append(dispatched, candidate.name)
				var original int
				if _, err := fmt.Sscanf(candidate.name, "exit-%04d", &original); err != nil {
					t.Fatal(err)
				}
				ttfb := int64(time.Duration(original+1) * time.Millisecond)
				measured.completed = append(measured.completed, measurement{index: i, worstDoH: time.Millisecond,
					cloudflare: &httpObservation{HTTPStatus: 204, TTFBNS: ttfb}, youtube: &httpObservation{HTTPStatus: 204, TTFBNS: ttfb}})
			}
			return measured, nil
		},
	}
	for round := range 2 {
		dispatched = nil
		result, err := runPrefilter(t.Context(), ProbeRequest{Input: input, Names: names, Options: opts}, definition)
		if err != nil {
			t.Fatal(err)
		}
		if result.Probed != 243 || result.QualifiedCount != 50 || len(result.AutoQuality.Sampling.Probes) != 243 {
			t.Fatalf("invalid full sample: %+v", result)
		}
		seen := make(map[string]bool)
		for _, name := range dispatched {
			if seen[name] {
				t.Fatal("candidate repeated")
			}
			seen[name] = true
		}
		if result.AutoQuality.Sampling.Universe != size || result.AutoQuality.Sampling.MinimumProbes != 243 {
			t.Fatal("sampling denominator changed")
		}
		data, err := os.ReadFile(autoProbeEvidencePath(opts.RuntimeDir))
		var evidence autoProbeEvidence
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(data, &evidence); err != nil {
			t.Fatal(err)
		}
		if evidence.Version != 1 || evidence.Phase != "qualification" || evidence.InputRevision != input.Revision ||
			evidence.CompletedAt.IsZero() || evidence.Result.SnapshotPath != "" ||
			!slices.Equal(evidence.Result.Qualified, result.Qualified) || len(evidence.Result.AutoQuality.Sampling.Probes) != 243 {
			t.Fatal("cold/warm qualification evidence was lost or falsely claimed publication")
		}
		if round == 0 {
			if result.AutoQuality.Sampling.Strategy != "geo_cold_start" || result.AutoQuality.ExploredCount != 0 || dispatched[0] != names[size-1] || dispatched[242] != names[size-243] {
				t.Fatal("cold start used local history or exploration instead of distance")
			}
			if !slices.Equal(result.Qualified, names[size-243:size-193]) {
				t.Fatal("cold sample did not retain globally fastest measured 50")
			}
		} else {
			if result.AutoQuality.Sampling.Strategy != "local_history_geo_rotation" || result.AutoQuality.HistoryMatches != 243 || result.AutoQuality.ExploredCount != 48 {
				t.Fatalf("warm strategy evidence: %+v", result.AutoQuality)
			}
			if dispatched[0] != names[size-243] || dispatched[4] != names[size-244] {
				t.Fatalf("local priority or fifth-slot exploration changed: %v", dispatched[:5])
			}
			if !slices.Equal(result.Qualified, names[size-291:size-241]) {
				t.Fatal("warm pool admitted stale cache instead of new global TTFB top50")
			}
		}
	}
}

func TestAutoGeoStageRequiresCurrentLocalHistoryAndKeepsAllNames(t *testing.T) {
	now := time.Now().UTC()
	proxies := []map[string]any{{"name": "far", "server": "same.invalid"}, {"name": "alias", "server": "same.invalid"}, {"name": "near", "server": "near.invalid"}, {"name": "unknown", "server": "unknown.invalid"}}
	candidates, err := autoPoolCandidates(proxies, []string{"far", "alias", "near", "unknown"})
	if err != nil || len(candidates) != 4 || candidates[0].fingerprint != candidates[1].fingerprint {
		t.Fatalf("global name universe was deduplicated: %v", err)
	}
	geo := map[string]autoGeography{candidates[0].fingerprint: {Known: true, DistanceKM: 1000}, candidates[2].fingerprint: {Known: true, DistanceKM: 1}}
	history := map[string]autoObservation{candidates[0].fingerprint: {WorstDoHNS: 1, LastProbedAt: now.Add(-time.Hour), EgressIP: "192.0.2.1", EgressProbedAt: now}}
	mode, _, _ := orderAutomaticCandidates(candidates, history, geo, now)
	if mode != "geo_cold_start" || candidates[0].name != "near" {
		t.Fatal("IP/legacy DoH activated warm mode")
	}
	far := candidates[1].fingerprint
	history[far] = autoObservation{WorstTTFBNS: 1, LastProbedAt: now.Add(time.Second)}
	if mode, _, _ := orderAutomaticCandidates(candidates, history, geo, now); mode != "geo_cold_start" {
		t.Fatal("future history activated warm mode")
	}
	history[far] = autoObservation{WorstTTFBNS: 100, LastProbedAt: now.Add(-time.Minute)}
	if mode, _, _ := orderAutomaticCandidates(candidates, history, geo, now); mode != "local_history_geo_rotation" || candidates[0].name != "far" {
		t.Fatal("matching local TTFB did not take priority")
	}
	rotated := interleaveOldest(candidates, history)
	if len(rotated) != 4 {
		t.Fatal("aliases were lost during rotation")
	}
}

func TestAutoGeoLegacyMigrationAndIPOnlyHistory(t *testing.T) {
	dir := t.TempDir()
	path := autoHistoryPath(dir)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	when := time.Now().UTC().Add(-time.Minute)
	for _, version := range []int{1, 2, 3} {
		document := autoHistory{Version: version, Nodes: map[string]autoObservation{"old": {WorstTTFBNS: 123, LastProbedAt: when}, "ip": {EgressIP: "::ffff:192.0.2.1", EgressProbedAt: when}}}
		data, _ := json.Marshal(document)
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		history, err := readAutoHistory(dir)
		if err != nil || !localAutoHistory(history["old"], time.Now()) || localAutoHistory(history["ip"], time.Now()) || history["ip"].EgressIP != "192.0.2.1" {
			t.Fatalf("migration from%d: %+v %v", version, history, err)
		}
		if err := writeAutoHistory(dir, []autoCandidate{{fingerprint: "old"}, {fingerprint: "ip"}}, history); err != nil {
			t.Fatal(err)
		}
		data, _ = os.ReadFile(path)
		if err := json.Unmarshal(data, &document); err != nil || document.Version != 4 {
			t.Fatal("new history schema not published")
		}
	}
}

func TestAutoRotationTreatsFutureAndDoHOnlyTimestampsAsUnknown(t *testing.T) {
	var candidates []autoCandidate
	history := make(map[string]autoObservation)
	now := time.Now().UTC()
	for i := range 7 {
		name := fmt.Sprint(i)
		candidates = append(candidates, autoCandidate{name: name, fingerprint: name})
		history[name] = autoObservation{WorstTTFBNS: int64(i + 1), LastProbedAt: now.Add(-time.Hour)}
	}
	history["5"] = autoObservation{WorstTTFBNS: 1, LastProbedAt: now.Add(time.Hour)}
	history["6"] = autoObservation{WorstDoHNS: 1, LastProbedAt: now.Add(-time.Minute)}
	ordered := interleaveOldest(candidates, history)
	if ordered[4].name != "5" || !ordered[4].exploration {
		t.Fatalf("future timestamp prevented unknown exploration: %v", candidateNames(ordered))
	}
}

func TestAutoGeoFailureDoesNotRunQualificationOrOverwriteHistory(t *testing.T) {
	dir := t.TempDir()
	path := autoHistoryPath(dir)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	original := []byte(`{"version":3,"nodes":{}}`)
	if err := os.WriteFile(path, original, 0600); err != nil {
		t.Fatal(err)
	}
	input, _ := poolcontract.NewInput([]map[string]any{{"name": "exit", "server": "edge.invalid"}})
	cause := errors.New("WAN country unavailable")
	definition, _ := definitionFor(poolcontract.AutoCapability, Options{})
	definition.Prefilter = autoPrefilter{geography: func(context.Context, []map[string]any, []autoCandidate, map[string]autoObservation, Options) (autoGeoResult, error) {
		return autoGeoResult{}, cause
	}, probe: func(context.Context, []map[string]any, []autoCandidate, int, Options) (autoBatchResult, error) {
		t.Fatal("geography failure silently probed in source order")
		return autoBatchResult{}, nil
	}}
	_, err := runPrefilter(t.Context(), ProbeRequest{Input: input, Names: []string{"exit"}, Options: Options{RuntimeDir: dir}}, definition)
	got, _ := os.ReadFile(path)
	if !errors.Is(err, cause) || string(got) != string(original) {
		t.Fatalf("failed prerequisite damaged state: %v", err)
	}
	if err := os.WriteFile(path, []byte(`{"version":999,"nodes":{}}`), 0600); err != nil {
		t.Fatal(err)
	}
	_, err = runPrefilter(t.Context(), ProbeRequest{Input: input, Names: []string{"exit"}, Options: Options{RuntimeDir: dir}}, definition)
	if err == nil || !strings.Contains(err.Error(), "unsupported automatic probe history") {
		t.Fatalf("invalid history silently became a cold start: %v", err)
	}
}

func TestMeasureEgressIPUsesVerifiedResponseRatherThanServerName(t *testing.T) {
	for _, test := range []struct {
		body   string
		status int
		want   string
	}{{`{"ip":"192.0.2.7"}`, 200, "192.0.2.7"}, {`{"ip":"2001:db8::1"}`, 200, "2001:db8::1"}, {`{"ip":"127.0.0.1"}`, 200, ""}, {`{"ip":"10.0.0.1"}`, 200, ""}, {`<html>error</html>`, 200, ""}, {`{"ip":"192.0.2.7"}`, 403, ""}} {
		t.Run(test.body+fmt.Sprint(test.status), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet {
					t.Error("IP discovery did not use GET")
				}
				w.WriteHeader(test.status)
				fmt.Fprint(w, test.body)
			}))
			defer server.Close()
			got := measureEgressIP(t.Context(), server.Client(), server.URL)
			if got.IP != test.want || got.CheckedAt.IsZero() || (got.Error != "") != (test.want == "") {
				t.Fatalf("incorrect IP evidence: %+v", got)
			}
		})
	}
}
