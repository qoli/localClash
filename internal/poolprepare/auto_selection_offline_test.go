package poolprepare

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"localclash/internal/capability"
	"localclash/internal/poolcontract"
)

// The fixture owns hidden truth. A selector receives names and, only when it
// requests a probe, a fresh measurement. Held-out outcomes and oracle membership
// are available to the evaluator only. Durations are virtual, not wall-clock
// sleeps. These deterministic worlds isolate coverage from measurement noise;
// they cannot validate a statistical policy or Internet performance.
type selectionOfflineWorld struct {
	input poolcontract.Input
	names []string
	exits map[string]selectionOfflineExit
}

type selectionOfflineExit struct {
	probeMS, webMS, apiMS int64
	timeouts              int
	rejected              bool
	oracle                bool
}

func newSelectionOfflineWorld(t *testing.T, count, bestStart, rejectedPrefix int, order []int) selectionOfflineWorld {
	t.Helper()
	w := selectionOfflineWorld{exits: make(map[string]selectionOfflineExit)}
	if order == nil {
		for i := range count {
			order = append(order, i)
		}
	}
	var proxies []map[string]any
	for _, i := range order {
		name := fmt.Sprintf("exit-%04d", i)
		exit := selectionOfflineExit{probeMS: 1800, webMS: 1600, apiMS: 1400, timeouts: 20, rejected: i < rejectedPrefix}
		if i >= bestStart && i < bestStart+poolcontract.QualifiedLimit {
			exit = selectionOfflineExit{probeMS: 100, webMS: 150, apiMS: 180, oracle: true}
		}
		w.names = append(w.names, name)
		w.exits[name] = exit
		proxies = append(proxies, map[string]any{"name": name, "type": "ss", "server": name + ".invalid"})
	}
	var err error
	w.input, err = poolcontract.NewInput(proxies)
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func (w selectionOfflineWorld) probe(name string) measurement {
	exit := w.exits[name]
	if exit.rejected {
		return measurement{cloudflare: &httpObservation{Error: "timeout"}}
	}
	ttfb := int64(time.Duration(exit.probeMS) * time.Millisecond)
	return measurement{
		worstDoH:   20 * time.Millisecond,
		cloudflare: &httpObservation{HTTPStatus: 204, TTFBNS: ttfb},
		youtube:    &httpObservation{HTTPStatus: 204, TTFBNS: ttfb},
	}
}

// Replay the real candidate ordering, admission, history and dispatch stopping
// rule. Only the network boundary is synthetic. Concurrency one makes the query
// trace reproducible and removes completion scheduling as a confounder.
func replaySelectionOfflineRound(t *testing.T, w selectionOfflineWorld, runtimeDir string) (capability.Result, []string) {
	t.Helper()
	if runtimeDir != "" {
		if err := os.MkdirAll(filepath.Dir(autoHistoryPath(runtimeDir)), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	var queried []string
	prober := func(ctx context.Context, _ []map[string]any, candidates []autoCandidate, needed int, opts Options) (autoBatchResult, error) {
		return runAutoProbes(ctx, len(candidates), opts.Concurrency, needed, func(_ context.Context, index int) measurement {
			name := candidates[index].name
			queried = append(queried, name)
			return w.probe(name)
		}), nil
	}
	result, err := qualifyAutoWithProbe(t.Context(), w.input, w.names, Options{RuntimeDir: runtimeDir, Concurrency: 1}, prober)
	if err != nil || len(result.Qualified) != poolcontract.QualifiedLimit || result.Probed != len(queried) {
		t.Fatalf("invalid replay result: %+v, queries=%d, error=%v", result, len(queried), err)
	}
	if result.AutoQuality.HistoryWarning != "" {
		t.Fatalf("history unavailable in persistent replay: %s", result.AutoQuality.HistoryWarning)
	}
	return result, queried
}

type selectionOfflineOutcome struct {
	Queries         int            `json:"queries"`
	DistinctQueried int            `json:"distinct_queried"`
	CandidateCount  int            `json:"candidate_count"`
	OracleMembers   int            `json:"oracle_members_of_50"`
	UntestedMembers int            `json:"untested_members"`
	Web             offlineOutcome `json:"held_out_web"`
	API             offlineOutcome `json:"held_out_api"`
}

func evaluateSelectionOffline(t *testing.T, w selectionOfflineWorld, members, queried []string) selectionOfflineOutcome {
	t.Helper()
	seen := make(map[string]bool)
	for _, name := range queried {
		seen[name] = true
	}
	result := selectionOfflineOutcome{Queries: len(queried), DistinctQueried: len(seen), CandidateCount: len(w.names)}
	heldOut := make(map[string]map[string][]offlineResponse)
	for _, name := range members {
		exit := w.exits[name]
		if exit.oracle {
			result.OracleMembers++
		}
		if !seen[name] {
			result.UntestedMembers++
		}
		heldOut[name] = make(map[string][]offlineResponse)
		for endpoint, elapsed := range map[string]int64{"web": exit.webMS, "api": exit.apiMS} {
			for request := range 100 {
				heldOut[name][endpoint] = append(heldOut[name][endpoint], offlineResponse{ttfbMS: elapsed, timeout: request < exit.timeouts})
			}
		}
	}
	result.Web = evaluateOfflinePool(t, members, heldOut, "web", 2000)
	result.API = evaluateOfflinePool(t, members, heldOut, "api", 2000)
	return result
}

func logSelectionOffline(t *testing.T, label string, result selectionOfflineOutcome) {
	t.Helper()
	data, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%s %s", label, data)
}

// Characterize the current production stopping rule, rather than feeding all
// candidates to the ranker. Both worlds give identical answers to the 10% sample
// but have different optimal pools among their unobserved exits. No policy using
// only this transcript could distinguish them or certify global optimality.
func TestAutoSelectionOfflineIndistinguishableUnobservedQuality(t *testing.T) {
	const count = 2452
	const budget = (count + 9) / 10
	var first capability.Result
	var firstQueries []string
	for _, bestStart := range []int{budget, count - poolcontract.QualifiedLimit} {
		w := newSelectionOfflineWorld(t, count, bestStart, 70, nil)
		result, queries := replaySelectionOfflineRound(t, w, "")
		outcome := evaluateSelectionOffline(t, w, result.Qualified, queries)
		if outcome.Queries != budget || outcome.DistinctQueried != budget || result.UnprobedCount != count-budget ||
			outcome.OracleMembers != 0 || outcome.UntestedMembers != 0 || outcome.Web.TimeoutRate != 0.2 || !outcome.Web.P90AtDeadline {
			t.Fatalf("evaluator failed to expose the unobserved better pool: %+v", outcome)
		}
		if firstQueries != nil && (!slices.Equal(firstQueries, queries) || !slices.Equal(first.Qualified, result.Qualified)) {
			t.Fatal("hidden truth leaked into candidate scheduling or membership")
		}
		first, firstQueries = result, queries
		logSelectionOffline(t, fmt.Sprintf("hidden_best_start=%d", bestStart), outcome)
	}
}

func TestAutoSelectionOfflineSourceOrderSensitivity(t *testing.T) {
	const count = 2452
	const budget = (count + 9) / 10
	for _, bestStart := range []int{0, count - poolcontract.QualifiedLimit} {
		w := newSelectionOfflineWorld(t, count, bestStart, 0, nil)
		result, queries := replaySelectionOfflineRound(t, w, "")
		outcome := evaluateSelectionOffline(t, w, result.Qualified, queries)
		want := 0
		if bestStart == 0 {
			want = poolcontract.QualifiedLimit
		}
		if outcome.OracleMembers != want || outcome.Queries != budget {
			t.Fatalf("unexpected source-order characterization: %+v", outcome)
		}
		logSelectionOffline(t, fmt.Sprintf("best_start=%d", bestStart), outcome)
	}
	// Fix the latent qualities, and change subscription order only. The selection
	// cannot see which 50 identities own the good held-out responses.
	var recalls []int
	for seed := range 32 {
		order := rand.New(rand.NewSource(int64(seed))).Perm(count)
		w := newSelectionOfflineWorld(t, count, count-poolcontract.QualifiedLimit, 0, order)
		result, queries := replaySelectionOfflineRound(t, w, "")
		outcome := evaluateSelectionOffline(t, w, result.Qualified, queries)
		if outcome.Queries != budget || outcome.UntestedMembers != 0 {
			t.Fatalf("unequal query budget or information leak: %+v", outcome)
		}
		recalls = append(recalls, outcome.OracleMembers)
	}
	t.Logf("32 fixed source-order permutations, same 10-percent query budget, oracle members = %v", recalls)
}

// A test-only coverage reference retains all observed measurements and sweeps
// candidate identities without repetition until every identity is queried. Its
// only input is the name list and its own query responses. It is deliberately
// simpler than a statistical racing policy and has no production integration.
type selectionOfflineSweep struct {
	names   []string
	query   func(string) measurement
	next    int
	known   map[string]measurement
	queried []string
}

func (s *selectionOfflineSweep) advance(budget int) []string {
	if s.known == nil {
		s.known = make(map[string]measurement)
	}
	for range budget {
		name := s.names[s.next%len(s.names)]
		s.next++
		s.known[name] = s.query(name)
		s.queried = append(s.queried, name)
	}
	var members []string
	for _, name := range s.names {
		if s.known[name].qualified() {
			members = append(members, name)
		}
	}
	slices.SortStableFunc(members, func(a, b string) int {
		x, y := s.known[a].worstTTFB(), s.known[b].worstTTFB()
		switch {
		case x < y:
			return -1
		case x > y:
			return 1
		default:
			return 0
		}
	})
	return members[:min(len(members), poolcontract.QualifiedLimit)]
}

func TestAutoSelectionOfflineRotationEventuallyMatchesCoverageReference(t *testing.T) {
	const count = 2452
	w := newSelectionOfflineWorld(t, count, count-poolcontract.QualifiedLimit, 0, nil)
	reference := selectionOfflineSweep{names: w.names, query: w.probe}
	runtimeDir := t.TempDir()
	var allQueries, referenceMembers []string
	var current capability.Result
	for range 50 {
		var queries []string
		current, queries = replaySelectionOfflineRound(t, w, runtimeDir)
		allQueries = append(allQueries, queries...)
		// Neither policy receives a larger query budget in any round.
		referenceMembers = reference.advance(len(queries))
	}
	currentOutcome := evaluateSelectionOffline(t, w, current.Qualified, allQueries)
	referenceOutcome := evaluateSelectionOffline(t, w, referenceMembers, reference.queried)
	if currentOutcome.Queries != referenceOutcome.Queries || currentOutcome.Queries != ((count+9)/10)*50 ||
		currentOutcome.OracleMembers != poolcontract.QualifiedLimit || referenceOutcome.OracleMembers != poolcontract.QualifiedLimit ||
		referenceOutcome.DistinctQueried != count || currentOutcome.DistinctQueried != count ||
		referenceOutcome.Web.P90MS != currentOutcome.Web.P90MS || referenceOutcome.Web.TimeoutRate != currentOutcome.Web.TimeoutRate {
		t.Fatalf("rotation starved part of the complete universe: production=%+v, reference=%+v", currentOutcome, referenceOutcome)
	}
	logSelectionOffline(t, "production_50_rounds", currentOutcome)
	logSelectionOffline(t, "coverage_reference_50_rounds", referenceOutcome)
}

// Coverage is necessary, but does not establish that the probe endpoints predict
// web/API quality. Even an exhaustive sweep must fail this deliberately reversed
// relationship. The evaluator must not manufacture a gain from lower probe TTFB.
func TestAutoSelectionOfflineFullCoverageCanStillChooseBadPool(t *testing.T) {
	w := newSelectionOfflineWorld(t, 75, 25, 0, nil)
	for _, name := range w.names[:25] {
		exit := w.exits[name]
		exit.probeMS = 50
		w.exits[name] = exit
	}
	reference := selectionOfflineSweep{names: w.names, query: w.probe}
	members := reference.advance(len(w.names))
	got := evaluateSelectionOffline(t, w, members, reference.queried)
	oracle := evaluateSelectionOffline(t, w, w.names[25:], reference.queried)
	if got.DistinctQueried != 75 || got.OracleMembers != 25 || got.Web.TimeoutRate <= oracle.Web.TimeoutRate ||
		got.Web.P90MS <= oracle.Web.P90MS || got.API.P90MS <= oracle.API.P90MS {
		t.Fatalf("full-coverage probe mismatch was hidden: selected=%+v, oracle=%+v", got, oracle)
	}
	logSelectionOffline(t, "full_coverage_proxy_mismatch", got)
	logSelectionOffline(t, "held_out_oracle", oracle)
}
