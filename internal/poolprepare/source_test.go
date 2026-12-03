package poolprepare

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"localclash/internal/mihomoapi"
	"localclash/internal/poolcontract"
)

func TestEvidenceOrderingIsTransitiveWithMissingObservations(t *testing.T) {
	weight := func(value float64) *float64 { return &value }
	candidates := []Candidate{
		{ID: "weighted-slow", History: &HistoryRecord{Verdict: Passed, Duration: 3 * time.Second}, Hints: MihomoHints{Weight: weight(90)}},
		{ID: "unknown-weight", History: &HistoryRecord{Verdict: Passed, Duration: 2 * time.Second}},
		{ID: "weighted-fast", History: &HistoryRecord{Verdict: Passed, Duration: time.Second}, Hints: MihomoHints{Weight: weight(10)}},
		{ID: "cost-slow", History: &HistoryRecord{Verdict: Passed, Duration: 3 * time.Second}, Hints: MihomoHints{History: []DelayObservation{{Delay: 10}}}},
		{ID: "unknown-cost", History: &HistoryRecord{Verdict: Passed}, Hints: MihomoHints{History: []DelayObservation{{Delay: 20}}}},
		{ID: "cost-fast", History: &HistoryRecord{Verdict: Passed, Duration: time.Second}, Hints: MihomoHints{History: []DelayObservation{{Delay: 30}}}},
		{ID: "no-observations"},
		{ID: "cancelled-history", History: &HistoryRecord{Verdict: Cancelled, CheckedAt: time.Unix(3, 0)}},
		{ID: "delay-only", Hints: MihomoHints{History: []DelayObservation{{Delay: 15}}}},
		{ID: "failed", History: &HistoryRecord{Verdict: Failed, CheckedAt: time.Unix(1, 0)}},
		{ID: "later-failure", History: &HistoryRecord{Verdict: TimedOut, CheckedAt: time.Unix(2, 0)}},
	}
	for _, a := range candidates {
		for _, b := range candidates {
			ab := cmp.Compare(compareCandidateEvidence(a, b), 0)
			if ab != -cmp.Compare(compareCandidateEvidence(b, a), 0) {
				t.Fatalf("ordering is not antisymmetric for %s and %s", a.ID, b.ID)
			}
			for _, c := range candidates {
				bc, ac := compareCandidateEvidence(b, c), compareCandidateEvidence(a, c)
				if ab < 0 && bc < 0 && ac >= 0 || ab == 0 && bc == 0 && ac != 0 {
					t.Fatalf("ordering is not transitive for %s, %s, %s", a.ID, b.ID, c.ID)
				}
			}
		}
	}
}

func TestHistoricalProviderCandidatesUseOneSnapshotInsteadOfPerExitRPCs(t *testing.T) {
	input := protocolInput(t, 100)
	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if r.URL.Path != "/providers/proxies/previous" {
			t.Errorf("unexpected discovery RPC %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		var proxies []map[string]any
		for i := 0; i < 100; i++ {
			proxies = append(proxies, map[string]any{"name": fmt.Sprintf("exit-%03d [Statsig US]", i), "type": "Shadowsocks", "alive": true})
		}
		json.NewEncoder(w).Encode(map[string]any{"proxies": proxies})
	}))
	defer server.Close()
	client, _ := mihomoapi.New(server.URL, "")
	source, err := NewCandidateSource(input, SourceSpec{Kind: "mihomo", HistoryProvider: "previous"}, client)
	if err != nil {
		t.Fatal(err)
	}
	var refs []ExitRef
	for _, candidate := range source.candidates {
		refs = append(refs, ExitRef{ID: candidate.ID, Names: candidate.Names})
	}
	resolved, err := source.Resolve(t.Context(), refs)
	if err != nil || requests != 1 || len(resolved.Candidates) != 100 {
		t.Fatalf("history discovery: requests=%d candidates=%d err=%v", requests, len(resolved.Candidates), err)
	}
	if resolved.Candidates[0].Name != "exit-000" {
		t.Fatal("runtime country override replaced subscription identity")
	}
}

func TestRuntimeSourceProvidesHintsButCannotQualifyAnExit(t *testing.T) {
	name := "US 出口/one"
	input, err := poolcontract.NewInput([]map[string]any{
		{"name": name, "type": "ss", "server": "one.invalid"},
		{"name": "second", "type": "ss", "server": "two.invalid"},
	})
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer local-test" {
			t.Error("missing controller authentication")
		}
		paths = append(paths, r.URL.EscapedPath())
		proxy := map[string]any{"name": name, "type": "Shadowsocks", "alive": true, "history": []any{map[string]any{"time": time.Now().UTC(), "delay": 12}}, "extra": map[string]any{"https://health.invalid": map[string]any{"alive": true, "history": []any{map[string]any{"time": time.Now().UTC(), "delay": 15}}}}}
		switch r.URL.Path {
		case "/group/US/TW/weights":
			json.NewEncoder(w).Encode(map[string]any{"weights": []any{map[string]any{"Name": name + " [Statsig US]", "Rank": "A", "Weight": 90}}})
		case "/proxies/" + name:
			json.NewEncoder(w).Encode(proxy)
		case "/proxies":
			json.NewEncoder(w).Encode(map[string]any{"proxies": map[string]any{name: proxy, "second": map[string]any{"name": "second", "type": "Shadowsocks", "alive": true}, "DIRECT": map[string]any{"name": "DIRECT", "type": "Direct"}, "Smart": map[string]any{"name": "Smart", "type": "Smart", "all": []string{name, "second"}}}})
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	client, _ := mihomoapi.New(server.URL, "local-test")
	client.HTTPClient = server.Client()
	spec := SourceSpec{Kind: "mihomo", WeightGroup: "US/TW"}
	source, err := NewCandidateSource(input, spec, client)
	if err != nil {
		t.Fatal(err)
	}
	id := source.candidates[0].ID
	resolved, err := source.Resolve(t.Context(), []ExitRef{{ID: id, Names: []string{name}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(resolved.Candidates) != 1 {
		t.Fatalf("resolve: %+v", resolved)
	}
	hints := resolved.Candidates[0].Hints
	if hints.Weight == nil || *hints.Weight != 90 || len(hints.Extra) != 1 || len(hints.History) != 1 {
		t.Fatalf("lost API hints: %+v", hints)
	}
	if !slices.Contains(paths, "/proxies/"+url.PathEscape(name)) || !slices.Contains(paths, "/group/US%2FTW/weights") {
		t.Fatalf("controller names were incorrectly escaped: %v", paths)
	}
	expanded, err := source.Expand(t.Context(), spec, []string{id})
	if err != nil || len(expanded.Candidates) != 1 || expanded.Candidates[0].Name != "second" {
		t.Fatalf("expansion: %+v, %v", expanded, err)
	}
	d := protocolDefinition()
	d.Source = spec
	test := protocolTest{definition: d, probe: func(_ context.Context, c Candidate) (ProbeResult, error) { return ProbeResult{Verdict: Failed}, nil }}
	run, err := Run(t.Context(), test, source, inertTransport{}, HistorySnapshot{}, 1)
	if err != nil || len(run.Qualified) != 0 {
		t.Fatalf("Mihomo health became service qualification: %+v, %v", run, err)
	}
}

func TestCandidateIdentityIncludesDialerAndRetainsAliases(t *testing.T) {
	definitions := []map[string]any{
		{"name": "helper", "type": "ss", "server": "relay.invalid"},
		{"name": "exit", "type": "ss", "server": "exit.invalid", "dialer-proxy": "helper"},
		{"name": "alias", "type": "ss", "server": "exit.invalid", "dialer-proxy": "helper"},
	}
	input, _ := poolcontract.NewInput(definitions)
	before, err := NewCandidateSource(input, SourceSpec{Kind: "input"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(before.candidates) != 1 || !slices.Equal(before.candidates[0].Names, []string{"exit", "alias"}) {
		t.Fatalf("alias/helper identity: %+v", before.candidates)
	}
	id := before.candidates[0].ID
	definitions[0]["server"] = "changed.invalid"
	input, _ = poolcontract.NewInput(definitions)
	after, err := NewCandidateSource(input, SourceSpec{Kind: "input"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := after.Resolve(t.Context(), []ExitRef{{ID: id, Names: []string{"exit", "alias"}}})
	if err != nil || len(resolved.Candidates) != 0 || after.candidates[0].ID == id {
		t.Fatalf("changed dialer reused old history: %+v, %v", resolved, err)
	}
}

func TestSourceRejectsIncompleteRuntimeInventory(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`{"proxies":{"broken":`)) }))
	defer server.Close()
	client, _ := mihomoapi.New(server.URL, "")
	source, _ := NewCandidateSource(protocolInput(t, 2), SourceSpec{Kind: "mihomo"}, client)
	if _, err := source.Expand(t.Context(), SourceSpec{Kind: "mihomo"}, nil); err == nil || !strings.Contains(err.Error(), "decode") {
		t.Fatalf("truncated source accepted: %v", err)
	}
}
