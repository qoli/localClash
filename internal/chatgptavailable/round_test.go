package chatgptavailable

import (
	"context"
	"errors"
	"net/netip"
	"testing"
)

func TestProbeRoundReusesOnlyCompletedObservationsWithinOneRefresh(t *testing.T) {
	round := NewProbeRound()
	candidates := []Candidate{{Name: "exit", Fingerprint: "fingerprint"}, {Name: "blocked", Fingerprint: "rejected"}}
	first := &MihomoProber{options: MihomoOptions{Round: round}, batchProbe: func(context.Context, []Candidate, int, int, map[netip.Addr]string, map[string]Observation) ([]Observation, error) {
		return []Observation{{Fingerprint: "fingerprint", Available: true, StatsigCountry: "TW"}, {Fingerprint: "rejected", Available: false}}, nil
	}}
	result, err := first.Probe(t.Context(), candidates, 50)
	if err != nil || len(result) != 2 || result[0].Reused {
		t.Fatalf("first measurements = %v, %v", result, err)
	}
	// The real batch path must need no isolated core or network requests when
	// both successful and rejected observations were completed in this round.
	second := &MihomoProber{options: MihomoOptions{Round: round, Concurrency: 2, CorePath: "missing-core"}}
	result, err = second.Probe(t.Context(), candidates, 50)
	if err != nil || len(result) != 2 || !result[0].Reused || !result[1].Reused || !result[0].Available || result[0].StatsigCountry != "TW" || result[1].Available {
		t.Fatalf("same-round measurements were lost or retested: %v, %v", result, err)
	}
	second.options.Round = NewProbeRound()
	if _, err := second.Probe(t.Context(), candidates, 50); err == nil {
		t.Fatal("a new refresh reused observations from the previous round")
	}
}

func TestProbeRoundDoesNotCacheInfrastructureFailures(t *testing.T) {
	round := NewProbeRound()
	cause := errors.New("isolated core failed")
	probe := &MihomoProber{options: MihomoOptions{Round: round}, batchProbe: func(context.Context, []Candidate, int, int, map[netip.Addr]string, map[string]Observation) ([]Observation, error) {
		return []Observation{{Fingerprint: "fingerprint", Available: false}}, cause
	}}
	if _, err := probe.Probe(t.Context(), []Candidate{{Fingerprint: "fingerprint"}}, 50); !errors.Is(err, cause) || len(round.observations) != 0 {
		t.Fatalf("infrastructure failure was cached as qualification evidence: %v, %v", round.observations, err)
	}
	if err := round.acquire(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer round.release()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := probe.Probe(ctx, []Candidate{{Fingerprint: "fingerprint"}}, 50); !errors.Is(err, context.Canceled) {
		t.Fatalf("waiting strategy ignored cancellation: %v", err)
	}
}
