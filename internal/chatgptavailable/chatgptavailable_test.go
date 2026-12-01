package chatgptavailable

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

type fakeProber struct {
	observations map[string]Observation
	err          error
}

type proberFunc func(context.Context, []Candidate, int) ([]Observation, error)

func (probe proberFunc) Probe(ctx context.Context, candidates []Candidate, limit int) ([]Observation, error) {
	return probe(ctx, candidates, limit)
}

func TestRebuildLimitedProbeSeparatesUnprobedNodesFromFailuresAndHistory(t *testing.T) {
	var proxies []map[string]any
	available := make(map[string]Observation)
	for i := range 60 {
		name := fmt.Sprintf("exit-%02d", i)
		proxies = append(proxies, map[string]any{"name": name, "type": "ss", "server": name + ".example"})
		available[name] = Observation{Available: true}
	}
	path := filepath.Join(t.TempDir(), "snapshot.json")
	if _, err := Rebuild(t.Context(), proxies, fakeProber{observations: available}, Options{SnapshotPath: path}); err != nil {
		t.Fatal(err)
	}
	probe := proberFunc(func(_ context.Context, candidates []Candidate, limit int) ([]Observation, error) {
		if limit != 50 {
			t.Errorf("probe target=%d, want 50", limit)
		}
		var observed []Observation
		for i, candidate := range candidates[:55] {
			observed = append(observed, Observation{Fingerprint: candidate.Fingerprint, Available: i >= 5})
		}
		return observed, nil
	})
	result, err := Rebuild(t.Context(), proxies, probe, Options{SnapshotPath: path, QualifiedLimit: 50})
	if err != nil {
		t.Fatal(err)
	}
	if result.Probed != 55 || result.UnprobedCount != 5 || result.UnavailableCount != 5 || result.QualifiedCount != 50 || result.RetainedCount != 0 {
		t.Fatalf("wrong limited-probe evidence: %+v", result)
	}
	if result.Qualified[0] != "exit-05" || result.Qualified[49] != "exit-54" {
		t.Fatalf("unprobed history was admitted: %v", result.Qualified)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var snapshot Snapshot
	if err := json.Unmarshal(data, &snapshot); err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Nodes) != 55 || strings.Contains(string(data), "exit-59") {
		t.Fatal("snapshot claimed a current observation for an unprobed candidate")
	}
}

func TestRebuildRejectsPartialProbeBeforeDistinctQuotaIsFilled(t *testing.T) {
	var proxies []map[string]any
	for i := range 60 {
		name := fmt.Sprintf("exit-%02d", i)
		proxies = append(proxies, map[string]any{"name": name, "type": "ss", "server": name + ".example"})
	}
	// Aliases of one passing fingerprint must not satisfy the distinct-probe quota.
	for i := range 50 {
		proxies = append(proxies, map[string]any{"name": fmt.Sprintf("alias-%02d", i), "type": "ss", "server": "exit-00.example"})
	}
	for _, limit := range []int{0, 50} {
		t.Run(fmt.Sprint(limit), func(t *testing.T) {
			probe := proberFunc(func(_ context.Context, candidates []Candidate, _ int) ([]Observation, error) {
				var observed []Observation
				for _, candidate := range candidates[:49] {
					observed = append(observed, Observation{Fingerprint: candidate.Fingerprint, Available: true})
				}
				return observed, nil
			})
			path := filepath.Join(t.TempDir(), "snapshot.json")
			_, err := Rebuild(t.Context(), proxies, probe, Options{SnapshotPath: path, QualifiedLimit: limit})
			if err == nil || !strings.Contains(err.Error(), "before filling") {
				t.Fatalf("incomplete probe accepted before quota: %v", err)
			}
			if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("invalid partial probe published a snapshot: %v", err)
			}
		})
	}
}

func TestLimitedRebuildKeepsAliasesBehindDistinctQualifiedExits(t *testing.T) {
	var proxies []map[string]any
	available := make(map[string]Observation)
	for i := range 60 {
		name := fmt.Sprintf("exit-%02d", i)
		proxies = append(proxies, map[string]any{"name": name, "type": "ss", "server": name + ".example"})
		available[name] = Observation{Available: true}
		if i == 0 {
			for alias := range 50 {
				proxies = append(proxies, map[string]any{"name": fmt.Sprintf("alias-%02d", alias), "type": "ss", "server": "exit-00.example"})
			}
		}
	}
	result, err := Rebuild(t.Context(), proxies, fakeProber{observations: available}, Options{
		SnapshotPath: filepath.Join(t.TempDir(), "snapshot.json"), QualifiedLimit: 50,
	})
	if err != nil {
		t.Fatal(err)
	}
	for i, name := range result.Qualified[:50] {
		if want := fmt.Sprintf("exit-%02d", i); name != want {
			t.Fatalf("alias crowded out a distinct qualified exit at %d: %s, want %s", i, name, want)
		}
	}
}

func TestSelectableProxyNamesKeepsAllProtocolsAndExcludesOnlyDialerHelpers(t *testing.T) {
	proxies := []map[string]any{
		{"name": "entry", "type": "ss", "server": "same.example", "port": 443},
		{"name": "HK ss", "type": "ss", "server": "same.example", "port": 443, "dialer-proxy": "entry"},
		{"name": "HK trojan", "type": "trojan", "server": "same.example", "port": 443},
	}
	names, err := SelectableProxyNames(proxies)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(names, []string{"HK ss", "HK trojan"}) {
		t.Fatalf("selectable names = %v, want protocol-distinct exits without helper", names)
	}
}

func (p fakeProber) Probe(_ context.Context, candidates []Candidate, _ int) ([]Observation, error) {
	if p.err != nil {
		return nil, p.err
	}
	out := make([]Observation, 0, len(candidates))
	for _, candidate := range candidates {
		observation := p.observations[candidate.Name]
		observation.Fingerprint = candidate.Fingerprint
		out = append(out, observation)
	}
	return out, nil
}

func TestRebuildPublishesOnlyQualifiedNodes(t *testing.T) {
	dir := t.TempDir()
	snapshotPath := filepath.Join(dir, "chatgpt.json")
	proxies := []map[string]any{
		{"name": "US 01", "type": "ss", "server": "us.example.com", "password": "secret-us"},
		{"name": "JP 01", "type": "trojan", "server": "jp.example.com", "password": "secret-jp"},
	}
	result, err := Rebuild(context.Background(), proxies, fakeProber{observations: map[string]Observation{
		"US 01": {Available: true, OAuthAttempts: 1, OAuthAdmissionStatus: oauthRegionSupported, OAuthHTTPStatus: 401, OAuthErrorCode: "token_expired", OAuthResponseBytes: 154, StatsigAttempts: 1, StatsigStatus: statsigReachable, StatsigHTTPStatus: 200, StatsigCountry: "US", ContentEncoding: "br", CompressedBytes: 250000, DecompressedBytes: 2800000, Duration: 120 * time.Millisecond},
		"JP 01": {Available: false, OAuthAttempts: 2, OAuthAdmissionStatus: oauthTransportFailure, OAuthError: "OAuth token timeout", Duration: 2 * time.Second},
	}}, Options{
		SnapshotPath: snapshotPath,
		Now:          func() time.Time { return time.Date(2026, 8, 15, 12, 0, 0, 0, time.UTC) },
	})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(result.Qualified, []string{"US 01"}) {
		t.Fatalf("qualified = %+v, want US 01", result.Qualified)
	}
	if !reflect.DeepEqual(result.StatsigCountries, map[string]string{"US 01": "US"}) {
		t.Fatalf("published Statsig countries = %v", result.StatsigCountries)
	}
	if result.Candidates != 2 || result.Probed != 2 || result.UnavailableCount != 1 {
		t.Fatalf("result counts = %+v", result)
	}
	data, err := os.ReadFile(snapshotPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"secret-us", "secret-jp", "us.example.com", "jp.example.com"} {
		if strings.Contains(string(data), secret) {
			t.Fatalf("snapshot leaked %q: %s", secret, data)
		}
	}
	if !strings.Contains(string(data), `"profile": "openai.chatgpt.oauth_statsig.v1"`) {
		t.Fatalf("snapshot missing profile: %s", data)
	}
	if !strings.Contains(string(data), fmt.Sprintf(`"version": %d`, SnapshotVersion)) || !strings.Contains(string(data), `"qualified": [`) || !strings.Contains(string(data), `"oauth_admission_status": "region_supported"`) || !strings.Contains(string(data), `"oauth_error_code": "token_expired"`) || !strings.Contains(string(data), `"statsig_status": "reachable"`) || !strings.Contains(string(data), `"statsig_country": "US"`) {
		t.Fatalf("snapshot missing current qualified nodes and OAuth plus Statsig evidence: %s", data)
	}
	qualified, err := LoadQualified(snapshotPath)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(qualified, []string{"US 01"}) {
		t.Fatalf("loaded qualified nodes = %+v, want US 01", qualified)
	}
}

func TestRebuildAssignsMeasuredCountryToAliasesOfTheSameChain(t *testing.T) {
	proxies := []map[string]any{
		{"name": "🇺🇸 alias", "type": "ss", "server": "landing.example", "dialer-proxy": "US entry"},
		{"name": "🇯🇵 alias", "type": "ss", "server": "landing.example", "dialer-proxy": "US entry"},
		{"name": "🇸🇬 other chain", "type": "ss", "server": "landing.example", "dialer-proxy": "SG entry"},
	}
	prober := fakeProber{observations: map[string]Observation{
		"🇺🇸 alias":       {Available: true, StatsigCountry: "DE"},
		"🇸🇬 other chain": {Available: true},
	}}
	result, err := Rebuild(t.Context(), proxies, prober, Options{SnapshotPath: filepath.Join(t.TempDir(), "snapshot.json")})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"🇺🇸 alias": "DE", "🇯🇵 alias": "DE"}
	if result.QualifiedCount != 3 || result.Probed != 2 || !reflect.DeepEqual(result.StatsigCountries, want) {
		t.Fatalf("result = %+v, want three qualified names and measured countries %v", result, want)
	}
}

func TestRebuildKeepsQualifiedNodeAndClearsCountryAfterStatsigFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "snapshot.json")
	proxies := []map[string]any{{"name": "US label", "type": "ss", "server": "exit.example"}}
	for _, statsig := range []Observation{
		{Available: true, OAuthAdmissionStatus: oauthRegionSupported, StatsigStatus: statsigReachable, StatsigCountry: "US"},
		{Available: true, OAuthAdmissionStatus: oauthRegionSupported, StatsigStatus: statsigReadLimitExceeded, StatsigError: "local Statsig response read limit"},
	} {
		result, err := Rebuild(t.Context(), proxies, fakeProber{observations: map[string]Observation{"US label": statsig}}, Options{SnapshotPath: path})
		if err != nil || !reflect.DeepEqual(result.Qualified, []string{"US label"}) || result.RetainedCount != 0 {
			t.Fatalf("Statsig metadata affected current qualification: %+v, %v", result, err)
		}
		if statsig.StatsigCountry == "" && len(result.StatsigCountries) != 0 {
			t.Fatalf("failed measurement reused a prior country: %v", result.StatsigCountries)
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var snapshot Snapshot
	if err := json.Unmarshal(data, &snapshot); err != nil {
		t.Fatal(err)
	}
	for _, node := range snapshot.Nodes {
		if !node.Available || node.StatsigCountry != "" || node.StatsigError != "local Statsig response read limit" {
			t.Fatalf("neutral country or original diagnostics lost: %+v", node)
		}
	}
}

func TestRebuildSelectedOnlyProbesEligibleNodes(t *testing.T) {
	snapshotPath := filepath.Join(t.TempDir(), "chatgpt.json")
	proxies := []map[string]any{
		{"name": "HK 01", "type": "ss", "server": "hk.example.com"},
		{"name": "US 01", "type": "ss", "server": "us.example.com"},
		{"name": "JP 01", "type": "ss", "server": "jp.example.com"},
	}
	result, err := RebuildSelected(context.Background(), proxies, []string{"US 01", "JP 01"}, fakeProber{observations: map[string]Observation{
		"US 01": {Available: true, OAuthAttempts: 1, OAuthAdmissionStatus: oauthRegionSupported},
		"JP 01": {Available: false, OAuthAttempts: 1, OAuthAdmissionStatus: oauthTransportFailure, OAuthError: "timeout"},
	}}, Options{SnapshotPath: snapshotPath})
	if err != nil {
		t.Fatal(err)
	}
	if result.Candidates != 2 || result.Probed != 2 || !reflect.DeepEqual(result.Qualified, []string{"US 01"}) {
		t.Fatalf("result = %+v, want only eligible candidates probed", result)
	}
}

func TestRebuildSelectedPublishesEmptyResultWithoutProbingWhenEligibleSetIsEmpty(t *testing.T) {
	snapshotPath := filepath.Join(t.TempDir(), "chatgpt.json")
	prober := fakeProber{err: errors.New("must not probe")}
	result, err := RebuildSelected(context.Background(), []map[string]any{{"name": "US 01", "type": "ss"}}, []string{}, prober, Options{SnapshotPath: snapshotPath})
	if err != nil || result.QualifiedCount != 0 || result.Probed != 0 || result.Candidates != 0 {
		t.Fatalf("result = %+v error = %v, want explicit empty capability without probe", result, err)
	}
	qualified, err := LoadQualified(snapshotPath)
	if err != nil || len(qualified) != 0 {
		t.Fatalf("qualified = %v error = %v, want published empty capability", qualified, err)
	}
}

func TestRebuildSelectedRejectsMissingEligibleCandidate(t *testing.T) {
	_, err := RebuildSelected(context.Background(), []map[string]any{{"name": "US 01"}}, []string{"JP 01"}, fakeProber{}, Options{SnapshotPath: filepath.Join(t.TempDir(), "chatgpt.json")})
	if err == nil || !strings.Contains(err.Error(), "JP 01") {
		t.Fatalf("error = %v, want missing eligible candidate", err)
	}
}

func TestRebuildPublishesExplicitEmptyResultAfterTotalLoss(t *testing.T) {
	dir := t.TempDir()
	snapshotPath := filepath.Join(dir, "chatgpt.json")
	proxies := []map[string]any{{"name": "US 01", "type": "ss", "server": "us.example.com", "password": "secret"}}
	available := fakeProber{observations: map[string]Observation{
		"US 01": {Available: true, OAuthAttempts: 1, OAuthAdmissionStatus: oauthRegionSupported, OAuthHTTPStatus: 401, OAuthErrorCode: "token_expired"},
	}}
	if _, err := Rebuild(context.Background(), proxies, available, Options{SnapshotPath: snapshotPath}); err != nil {
		t.Fatal(err)
	}
	unavailable := fakeProber{observations: map[string]Observation{
		"US 01": {Available: false, OAuthAttempts: 3, OAuthError: "timeout"},
	}}
	result, err := Rebuild(context.Background(), proxies, unavailable, Options{SnapshotPath: snapshotPath})
	if err != nil || result.QualifiedCount != 0 || result.ObservedQualifiedCount != 0 || result.UnavailableCount != 1 {
		t.Fatalf("result = %+v error = %v, want explicit empty capability", result, err)
	}
	qualified, err := LoadQualified(snapshotPath)
	if err != nil || len(qualified) != 0 {
		t.Fatalf("qualified = %v error = %v, want published empty capability", qualified, err)
	}
}

func TestRebuildDoesNotAdmitNewUnavailableCandidate(t *testing.T) {
	snapshotPath := filepath.Join(t.TempDir(), "chatgpt.json")
	result, err := Rebuild(context.Background(), []map[string]any{{"name": "US 01", "type": "ss"}}, fakeProber{observations: map[string]Observation{
		"US 01": {Available: false, OAuthAttempts: 3, OAuthError: "timeout"},
	}}, Options{SnapshotPath: snapshotPath})
	if err != nil {
		t.Fatal(err)
	}
	if result.QualifiedCount != 0 || result.RetainedCount != 0 || result.ObservedQualifiedCount != 0 {
		t.Fatalf("result = %+v, want unavailable new candidate excluded", result)
	}
}

func TestRebuildServiceRejectionPublishesExplicitEmptyResult(t *testing.T) {
	snapshotPath := filepath.Join(t.TempDir(), "chatgpt.json")
	proxies := []map[string]any{{"name": "HK 01", "type": "vless", "server": "hk.example.com"}}
	available := fakeProber{observations: map[string]Observation{
		"HK 01": {
			Available: true, OAuthAttempts: 1, OAuthAdmissionStatus: oauthRegionSupported,
			OAuthHTTPStatus: 401, OAuthErrorCode: "token_expired",
		},
	}}
	if _, err := Rebuild(context.Background(), proxies, available, Options{SnapshotPath: snapshotPath}); err != nil {
		t.Fatal(err)
	}
	rejected := fakeProber{observations: map[string]Observation{
		"HK 01": {
			ServiceRejected: true, OAuthAttempts: 1, OAuthAdmissionStatus: oauthRegionUnsupported,
			OAuthHTTPStatus: 403, OAuthErrorCode: oauthRegionUnsupported, OAuthError: "OAuth token endpoint rejected the egress region",
		},
	}}
	result, err := Rebuild(context.Background(), proxies, rejected, Options{SnapshotPath: snapshotPath})
	if err != nil || result.QualifiedCount != 0 || result.UnavailableCount != 1 {
		t.Fatalf("result = %+v error = %v, want explicit empty capability after service rejection", result, err)
	}
}

func TestRebuildNetworkFailureImmediatelyRemovesPreviouslyQualifiedNode(t *testing.T) {
	snapshotPath := filepath.Join(t.TempDir(), "chatgpt.json")
	proxies := []map[string]any{
		{"name": "US 01", "type": "vless", "server": "us.example.com"},
		{"name": "JP 01", "type": "vless", "server": "jp.example.com"},
	}
	available := fakeProber{observations: map[string]Observation{
		"US 01": {Available: true, OAuthAttempts: 1, OAuthAdmissionStatus: oauthRegionSupported, OAuthHTTPStatus: 401, OAuthErrorCode: "token_expired"},
		"JP 01": {Available: true, OAuthAttempts: 1, OAuthAdmissionStatus: oauthRegionSupported, OAuthHTTPStatus: 401, OAuthErrorCode: "token_expired"},
	}}
	if _, err := Rebuild(context.Background(), proxies, available, Options{SnapshotPath: snapshotPath}); err != nil {
		t.Fatal(err)
	}
	networkFailure := fakeProber{observations: map[string]Observation{
		"US 01": {OAuthAttempts: 3, OAuthAdmissionStatus: oauthTransportFailure, OAuthError: "connection reset by peer"},
		"JP 01": {Available: true, OAuthAttempts: 1, OAuthAdmissionStatus: oauthRegionSupported, OAuthHTTPStatus: 401, OAuthErrorCode: "token_expired"},
	}}
	result, err := Rebuild(context.Background(), proxies, networkFailure, Options{SnapshotPath: snapshotPath})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(result.Qualified, []string{"JP 01"}) || result.RetainedCount != 0 || result.UnavailableCount != 1 {
		t.Fatalf("result = %+v, want failed US node removed immediately", result)
	}
}

func TestRebuildDoesNotPublishWhenProbeInfrastructureFails(t *testing.T) {
	snapshotPath := filepath.Join(t.TempDir(), "chatgpt.json")
	_, err := Rebuild(context.Background(), []map[string]any{{"name": "US 01", "type": "ss"}}, fakeProber{err: errors.New("core failed")}, Options{SnapshotPath: snapshotPath})
	if err == nil || !strings.Contains(err.Error(), "core failed") {
		t.Fatalf("error = %v, want core failure", err)
	}
	if _, statErr := os.Stat(snapshotPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("snapshot exists after probe failure: %v", statErr)
	}
}

func TestRebuildCandidatePublishesEmptyWithoutMutatingPromotedSnapshot(t *testing.T) {
	dir := t.TempDir()
	promoted := filepath.Join(dir, "promoted.json")
	candidate := filepath.Join(dir, "transaction", "candidate.json")
	proxies := []map[string]any{{"name": "US 01", "type": "ss", "server": "us.example.com"}}
	available := fakeProber{observations: map[string]Observation{
		"US 01": {Available: true, OAuthAttempts: 1, OAuthAdmissionStatus: oauthRegionSupported, OAuthHTTPStatus: 401, OAuthErrorCode: "token_expired"},
	}}
	if _, err := Rebuild(context.Background(), proxies, available, Options{SnapshotPath: promoted}); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(promoted)
	if err != nil {
		t.Fatal(err)
	}
	unavailable := fakeProber{observations: map[string]Observation{
		"US 01": {OAuthAttempts: 3, OAuthAdmissionStatus: oauthTransportFailure, OAuthError: "timeout"},
	}}
	result, err := Rebuild(context.Background(), proxies, unavailable, Options{SnapshotPath: candidate, PreviousSnapshotPath: promoted})
	if err != nil || result.QualifiedCount != 0 || result.UnavailableCount != 1 {
		t.Fatalf("result = %+v error = %v, want explicit empty candidate capability", result, err)
	}
	after, err := os.ReadFile(promoted)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Fatalf("candidate rebuild mutated promoted snapshot")
	}
	qualified, err := LoadQualified(candidate)
	if err != nil || len(qualified) != 0 {
		t.Fatalf("candidate qualified = %v error = %v, want explicit empty candidate", qualified, err)
	}
}

func TestBuildCandidatesDeduplicatesEquivalentProxyDefinitions(t *testing.T) {
	proxies := []map[string]any{
		{"name": "US 01", "type": "ss", "server": "same.example", "password": "secret"},
		{"name": "US copy", "type": "ss", "server": "same.example", "password": "secret"},
	}
	candidates, names, err := buildCandidates(proxies)
	if err != nil {
		t.Fatal(err)
	}
	if len(candidates) != 1 {
		t.Fatalf("candidate count = %d, want 1", len(candidates))
	}
	if got := names[candidates[0].Fingerprint]; !reflect.DeepEqual(got, []string{"US 01", "US copy"}) {
		t.Fatalf("deduplicated names = %+v", got)
	}
}

func TestReadSnapshotTreatsLegacyQualificationsAsAbsent(t *testing.T) {
	tests := []struct {
		name    string
		version int
		profile string
	}{
		{name: "mobile-v1", version: 1, profile: "openai.chatgpt.mobile.v1"},
		{name: "statsig-v5", version: 5, profile: "openai.chatgpt.statsig.v1"},
		{name: "oauth-v6", version: 6, profile: "openai.chatgpt.oauth_token.v1"},
		{name: "intersection-v6", version: 6, profile: ProfileID},
		{name: "domain-only-v7", version: 7, profile: ProfileID},
		{name: "domain-first-v8", version: 8, profile: ProfileID},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "chatgpt.json")
			legacy := fmt.Sprintf(`{
  "version": %d,
  "profile": %q,
  "updated_at": "2026-08-14T00:00:00Z",
  "nodes": {
    "old": {"name":"HK 01","available":true,"observed_available":true,"attempts":1,"checked_at":"2026-08-14T00:00:00Z","duration_ms":1}
  }
}`, test.version, test.profile)
			if err := os.WriteFile(path, []byte(legacy), 0o600); err != nil {
				t.Fatal(err)
			}
			snapshot, exists, err := readSnapshot(path)
			if err != nil {
				t.Fatal(err)
			}
			if exists || snapshot.Nodes != nil {
				t.Fatalf("legacy snapshot = %+v, exists=%v; want absent migration baseline", snapshot, exists)
			}
			if _, err := LoadQualified(path); err == nil || !strings.Contains(err.Error(), "run subscription refresh") {
				t.Fatalf("legacy qualification must require refresh: %v", err)
			}
		})
	}
}

func TestLoadQualifiedRequiresCurrentSnapshot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing.json")
	_, err := LoadQualified(path)
	if err == nil || !strings.Contains(err.Error(), "run subscription refresh") {
		t.Fatalf("error = %v, want explicit missing snapshot instruction", err)
	}
}

func TestRebuildPersistsIPRejectionEvidence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "chatgpt.json")
	ip := &IPVerification{
		RegionRejected: true,
		Resolutions:    []IPResolution{{Endpoint: "oauth", Host: "auth.openai.com", Family: "ipv4", Addresses: []string{"192.0.2.1"}, Attempts: 1}},
		Paths:          []IPPathObservation{{Endpoint: "oauth", Host: "auth.openai.com", Family: "ipv4", Address: "192.0.2.1", Status: oauthRegionUnsupported, Attempts: 1, HTTPStatus: 403, ErrorCode: oauthRegionUnsupported}},
	}
	proxies := []map[string]any{{"name": "HK", "type": "ss", "server": "example.com"}}
	_, err := Rebuild(context.Background(), proxies, fakeProber{observations: map[string]Observation{
		"HK": {ServiceRejected: true, IPVerification: ip},
	}}, Options{SnapshotPath: path})
	if err != nil {
		t.Fatal(err)
	}
	snapshot, exists, err := readSnapshot(path)
	if err != nil || !exists || len(snapshot.Qualified) != 0 {
		t.Fatalf("snapshot = %+v, exists=%v err=%v", snapshot, exists, err)
	}
	for _, node := range snapshot.Nodes {
		if !node.ServiceRejected || !reflect.DeepEqual(node.IPVerification, ip) {
			t.Fatalf("lost IP rejection evidence: %+v", node)
		}
	}
}

func TestLoadQualifiedRejectsMalformedCurrentSnapshot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "chatgpt.json")
	data := fmt.Sprintf(`{
  "version": %d,
  "profile": "openai.chatgpt.oauth_statsig.v1",
  "updated_at": "2026-08-15T00:00:00Z",
  "qualified": ["US 01", "US 01"],
  "nodes": {}
}`, SnapshotVersion)
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := LoadQualified(path)
	if err == nil || !strings.Contains(err.Error(), "duplicate qualified node") {
		t.Fatalf("error = %v, want malformed snapshot rejection", err)
	}
}
