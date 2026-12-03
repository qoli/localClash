package poolprepare

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"localclash/internal/poolcontract"
)

type protocolTest struct {
	definition TestDefinition
	probe      func(context.Context, Candidate) (ProbeResult, error)
}

func (p protocolTest) Definition() TestDefinition { return p.definition }
func (p protocolTest) Order(_ context.Context, c []Candidate) ([]Candidate, error) {
	return OrderByEvidence(c), nil
}
func (p protocolTest) Probe(ctx context.Context, c Candidate, _ ProbeTransport) (ProbeResult, error) {
	return p.probe(ctx, c)
}

type inertTransport struct{ failure error }

func (t inertTransport) Open(context.Context, []Candidate) (ProbeTransport, error) {
	if t.failure != nil {
		return nil, t.failure
	}
	return t, nil
}
func (inertTransport) HTTPClient(Candidate) (*http.Client, error) {
	return nil, errors.New("no HTTP client in scheduler test")
}
func (inertTransport) DialContext(context.Context, Candidate, string) (net.Conn, error) {
	return nil, errors.New("controlled SMTP refusal")
}
func (inertTransport) Err() error   { return nil }
func (inertTransport) Close() error { return nil }

func protocolInput(t *testing.T, count int) poolcontract.Input {
	t.Helper()
	var definitions []map[string]any
	for index := 0; index < count; index++ {
		definitions = append(definitions, map[string]any{"name": fmt.Sprintf("exit-%03d", index), "type": "ss", "server": fmt.Sprintf("exit-%03d.invalid", index)})
	}
	input, err := poolcontract.NewInput(definitions)
	if err != nil {
		t.Fatal(err)
	}
	return input
}
func protocolDefinition() TestDefinition {
	return TestDefinition{ID: "test.communication", Version: 1, Source: SourceSpec{Kind: "input"}, Budget: Budget{Mode: ExitBudget, Exits: 3}, ExitTimeout: time.Second, Delivery: DeliveryPolicy{Minimum: 1, OnInsufficient: PublishCurrent}}
}
func protocolHistory(d TestDefinition, candidates []Candidate) HistorySnapshot {
	h := HistorySnapshot{ProtocolVersion: ProtocolVersion, TestID: d.ID, TestVersion: d.Version, Records: map[string]HistoryRecord{}}
	for _, c := range candidates {
		h.Records[c.ID] = HistoryRecord{Names: c.Names, Verdict: Passed, CheckedAt: time.Now().Add(-time.Hour)}
	}
	return h
}

func TestHistoryCandidatesMustPassAgainWithinTheSameBudget(t *testing.T) {
	input := protocolInput(t, 9)
	d := protocolDefinition()
	source, err := NewCandidateSource(input, d.Source, nil)
	if err != nil {
		t.Fatal(err)
	}
	good := source.candidates[6:]
	history := protocolHistory(d, good)
	test := protocolTest{definition: d, probe: func(_ context.Context, c Candidate) (ProbeResult, error) {
		verdict := Failed
		if slices.ContainsFunc(good, func(g Candidate) bool { return c.ID == g.ID }) {
			verdict = Passed
		}
		return ProbeResult{Verdict: verdict}, nil
	}}
	without, err := Run(t.Context(), test, source, inertTransport{}, HistorySnapshot{}, 16)
	if err != nil || len(without.Qualified) != 0 || without.Usage.Started != 3 {
		t.Fatalf("full-input run: %+v, %v", without, err)
	}
	with, err := Run(t.Context(), test, source, inertTransport{}, history, 16)
	if err != nil || len(with.Qualified) != 3 || with.HistoryTested != 3 || with.HistoryPassed != 3 || with.Usage.Started != 3 {
		t.Fatalf("history run: %+v, %v", with, err)
	}
	// Exactly the same old successes now fail. They must all disappear from
	// delivery, rather than being retained, relabelled or replaced by untested exits.
	test.probe = func(context.Context, Candidate) (ProbeResult, error) { return ProbeResult{Verdict: Failed}, nil }
	failed, err := Run(t.Context(), test, source, inertTransport{}, history, 16)
	if err != nil || len(failed.Qualified) != 0 || failed.HistoryPassed != 0 || failed.Delivery.Sufficient || !failed.Delivery.Publish {
		t.Fatalf("stale history admitted: %+v, %v", failed, err)
	}
}

func TestMinimumIsNotAMembershipLimit(t *testing.T) {
	input := protocolInput(t, 73)
	d := protocolDefinition()
	d.Budget = Budget{Mode: TimeBudget, Duration: time.Second}
	d.Delivery.Minimum = 8
	source, _ := NewCandidateSource(input, d.Source, nil)
	test := protocolTest{definition: d, probe: func(context.Context, Candidate) (ProbeResult, error) { return ProbeResult{Verdict: Passed}, nil }}
	result, err := Run(t.Context(), test, source, inertTransport{}, HistorySnapshot{}, 16)
	if err != nil || len(result.Qualified) != 73 || result.Usage.Started != 73 || !result.Delivery.Sufficient {
		t.Fatalf("passes were truncated: %+v, %v", result, err)
	}
}

func TestEmptyHistoryEnvelopeStillRunsFreshTests(t *testing.T) {
	d := protocolDefinition()
	source, _ := NewCandidateSource(protocolInput(t, 1), d.Source, nil)
	test := protocolTest{definition: d, probe: func(context.Context, Candidate) (ProbeResult, error) { return ProbeResult{Verdict: Passed}, nil }}
	previous := HistorySnapshot{ProtocolVersion: ProtocolVersion, TestID: d.ID, TestVersion: d.Version}
	result, err := Run(t.Context(), test, source, inertTransport{}, previous, 1)
	if err != nil || len(result.Qualified) != 1 || result.Usage.Started != 1 || len(result.History.Records) != 1 {
		t.Fatalf("empty history bypassed or broke testing: %+v, %v", result, err)
	}
}

func TestElapsedBudgetSpendsLessTimeOnKnownFailingSamples(t *testing.T) {
	d := protocolDefinition()
	d.Budget = Budget{Mode: TimeBudget, Duration: 100 * time.Millisecond}
	source, _ := NewCandidateSource(protocolInput(t, 9), d.Source, nil)
	good := source.candidates[6:]
	test := protocolTest{definition: d, probe: func(ctx context.Context, c Candidate) (ProbeResult, error) {
		if slices.ContainsFunc(good, func(g Candidate) bool { return g.ID == c.ID }) {
			return ProbeResult{Verdict: Passed}, nil
		}
		<-ctx.Done()
		return ProbeResult{Verdict: Failed}, nil
	}}
	cold, err := Run(t.Context(), test, source, inertTransport{}, HistorySnapshot{}, 1)
	if err != nil || len(cold.Qualified) != 0 {
		t.Fatalf("cold budget: %+v, %v", cold, err)
	}
	warm, err := Run(t.Context(), test, source, inertTransport{}, protocolHistory(d, good), 1)
	if err != nil || len(warm.Qualified) != 3 || warm.HistoryTested != 3 || warm.HistoryPassed != 3 || warm.StopReason != "budget_exhausted" {
		t.Fatalf("history budget: %+v, %v", warm, err)
	}
}

func TestExitBudgetDoesNotOvershootWithConcurrentWorkers(t *testing.T) {
	d := protocolDefinition()
	d.Budget.Exits = 5
	source, _ := NewCandidateSource(protocolInput(t, 100), d.Source, nil)
	var calls atomic.Int64
	test := protocolTest{definition: d, probe: func(context.Context, Candidate) (ProbeResult, error) {
		calls.Add(1)
		return ProbeResult{Verdict: Failed}, nil
	}}
	result, err := Run(t.Context(), test, source, inertTransport{}, HistorySnapshot{}, 32)
	if err != nil || calls.Load() != 5 || result.Usage.Started != 5 || result.StopReason != "budget_exhausted" {
		t.Fatalf("count budget: calls=%d, %+v, %v", calls.Load(), result, err)
	}
}

func TestTimeBudgetPreservesOnlyCompletedFreshPasses(t *testing.T) {
	d := protocolDefinition()
	d.Budget = Budget{Mode: TimeBudget, Duration: 30 * time.Millisecond}
	source, _ := NewCandidateSource(protocolInput(t, 10), d.Source, nil)
	previous := protocolHistory(d, source.candidates)
	var calls atomic.Int64
	test := protocolTest{definition: d, probe: func(ctx context.Context, _ Candidate) (ProbeResult, error) {
		if calls.Add(1) == 1 {
			return ProbeResult{Verdict: Passed}, nil
		}
		<-ctx.Done()
		return ProbeResult{Verdict: Failed}, nil
	}}
	result, err := Run(t.Context(), test, source, inertTransport{}, previous, 1)
	if err != nil || len(result.Qualified) != 1 || result.StopReason != "budget_exhausted" || result.Usage.Cancelled != 1 || !result.Delivery.Publish {
		t.Fatalf("time budget: %+v, %v", result, err)
	}
	if result.Usage.Started != 2 || result.Usage.Completed != 1 {
		t.Fatalf("unfinished communication counted as completed: %+v", result.Usage)
	}
}

func TestExplicitInsufficientDeliveryNeverAddsUnqualifiedExits(t *testing.T) {
	for _, action := range []InsufficientAction{PublishCurrent, PublishEmpty, FailDelivery} {
		t.Run(string(action), func(t *testing.T) {
			d := protocolDefinition()
			d.Delivery = DeliveryPolicy{Minimum: 8, OnInsufficient: action}
			source, _ := NewCandidateSource(protocolInput(t, 3), d.Source, nil)
			test := protocolTest{definition: d, probe: func(_ context.Context, c Candidate) (ProbeResult, error) {
				v := Failed
				if c.Name == "exit-000" {
					v = Passed
				}
				return ProbeResult{Verdict: v}, nil
			}}
			result, err := Run(t.Context(), test, source, inertTransport{}, HistorySnapshot{}, 2)
			if result.Delivery.Sufficient || result.Delivery.Qualified != 1 {
				t.Fatalf("readiness hidden: %+v", result.Delivery)
			}
			if action == FailDelivery {
				if err == nil || result.Delivery.Publish {
					t.Fatal("insufficient delivery did not fail")
				}
				return
			}
			if err != nil || !result.Delivery.Publish {
				t.Fatal(result, err)
			}
			want := 1
			if action == PublishEmpty {
				want = 0
			}
			if len(result.Qualified) != want {
				t.Fatalf("delivered %d, want %d", len(result.Qualified), want)
			}
		})
	}
}

func TestCancellationAndTransportFailureDoNotPublish(t *testing.T) {
	d := protocolDefinition()
	source, _ := NewCandidateSource(protocolInput(t, 3), d.Source, nil)
	test := protocolTest{definition: d, probe: func(context.Context, Candidate) (ProbeResult, error) { return ProbeResult{Verdict: Passed}, nil }}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	result, err := Run(ctx, test, source, inertTransport{}, HistorySnapshot{}, 2)
	if !errors.Is(err, context.Canceled) || result.Delivery.Publish || len(result.Qualified) != 0 {
		t.Fatalf("cancelled: %+v, %v", result, err)
	}
	failure := errors.New("isolated runtime unavailable")
	result, err = Run(t.Context(), test, source, inertTransport{failure: failure}, HistorySnapshot{}, 2)
	if !errors.Is(err, failure) || result.Delivery.Publish {
		t.Fatalf("transport: %+v, %v", result, err)
	}
}
