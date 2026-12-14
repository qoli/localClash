package poolprepare

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"localclash/internal/capability"
	"localclash/internal/poolcontract"
)

func TestLivePreparationPublishesOnlyThroughRuntime(t *testing.T) {
	pool, _ := poolcontract.Lookup(poolcontract.SMTPCapability)
	input, reader := automaticInventory(t, time.Now(), 2)
	runtime := t.TempDir()
	path := filepath.Join(runtime, pool.Path(input.Revision))
	opts := Options{
		RuntimeDir: runtime, Reader: reader, Transport: inertTransport{},
		Live: &LiveProviders{WeightGroups: map[string]string{pool.Provider: poolcontract.FullGroup}},
	}
	prepare := func() ([]capability.Result, error) {
		return Prepare(t.Context(), input, []poolcontract.Pool{pool}, opts)
	}
	if _, err := prepare(); err == nil {
		t.Fatal("missing live publisher must not fall back to offline publication")
	}
	rejected := errors.New("runtime changed")
	calls := 0
	opts.Live.Publish = func(p poolcontract.Pool, got string, result capability.Result) error {
		calls++
		if p != pool || got != path || result.Probed != 2 {
			t.Fatalf("publisher received %v, %s, %d probes", p, got, result.Probed)
		}
		var run RunResult
		if err := json.Unmarshal(result.CommunicationTest, &run); err != nil {
			t.Fatal(err)
		}
		want := SourceSpec{Kind: "mihomo", HistoryProvider: pool.Provider, WeightGroup: poolcontract.FullGroup}
		if run.Definition.Source != want {
			t.Fatalf("source = %+v, want %+v", run.Definition.Source, want)
		}
		if calls == 1 {
			return rejected
		}
		return nil
	}
	if results, err := prepare(); !errors.Is(err, rejected) || len(results) != 0 {
		t.Fatalf("failed publication: %d results, %v", len(results), err)
	}
	if results, err := prepare(); err != nil || len(results) != 1 || results[0].SnapshotPath != path || calls != 2 {
		t.Fatalf("second publication: calls=%d, results=%d, err=%v", calls, len(results), err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("offline writer touched a live provider: %v", err)
	}
}

func TestPrepareRetestsEvenACurrentProviderAndPreservesItOnInfrastructureFailure(t *testing.T) {
	pool, _ := poolcontract.Lookup(poolcontract.SMTPCapability)
	input := protocolInput(t, 1)
	runtime := t.TempDir()
	path := filepath.Join(runtime, pool.Path(input.Revision))
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	previous, _, err := poolcontract.ProviderData(pool, input, []string{"exit-000"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := poolcontract.WriteFile(path, previous); err != nil {
		t.Fatal(err)
	}
	failure := errors.New("fresh transport unavailable")
	_, err = Prepare(t.Context(), input, []poolcontract.Pool{pool}, Options{RuntimeDir: runtime, Transport: inertTransport{failure: failure}})
	if !errors.Is(err, failure) {
		t.Fatalf("prepared provider bypassed fresh communication: %v", err)
	}
	if after, err := os.ReadFile(path); err != nil || !bytes.Equal(after, previous) {
		t.Fatal("failed preparation replaced the provider", err)
	}
}

func TestSMTPPreparationPublishesOnlyFreshPassesWhenBelowMinimum(t *testing.T) {
	pool, _ := poolcontract.Lookup(poolcontract.SMTPCapability)
	input := protocolInput(t, 3)
	runtime := t.TempDir()
	results, err := Prepare(t.Context(), input, []poolcontract.Pool{pool}, Options{RuntimeDir: runtime, Transport: inertTransport{}})
	if err != nil || len(results) != 1 {
		t.Fatal(results, err)
	}
	result := results[0]
	if result.QualifiedCount != 0 || result.Probed != 3 || result.SMTPQuality.Passed != 0 || result.RetainedCount != 0 {
		t.Fatalf("unqualified SMTP fallback: %+v", result)
	}
	proxies, err := poolcontract.ReadProviderProxies(filepath.Join(runtime, pool.Path(input.Revision)))
	if err != nil || len(proxies) != 1 || proxies[0]["type"] != "reject" {
		t.Fatalf("empty qualification must remain explicit: %v, %v", proxies, err)
	}
}

func TestCandidatePoolsQualifyConcurrently(t *testing.T) {
	auto, _ := poolcontract.Lookup(poolcontract.SMTPCapability)
	chatgpt, _ := poolcontract.Lookup(poolcontract.ChatGPTCapability)
	jobs := []poolPreparation{{pool: auto}, {pool: chatgpt}}
	started := make(chan string, len(jobs))
	release := make(chan struct{})
	done := make(chan struct{})
	chatgptError := errors.New("chatgpt probe failed")
	go func() {
		qualifyPreparations(jobs, func(pool poolcontract.Pool) (capability.Result, error) {
			started <- pool.Capability
			<-release
			if pool == chatgpt {
				return capability.Result{}, chatgptError
			}
			return capability.Result{Profile: pool.Capability, Probed: 1000}, nil
		})
		close(done)
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	observed := make(map[string]bool)
	for range jobs {
		select {
		case profile := <-started:
			observed[profile] = true
		case <-ctx.Done():
			close(release)
			<-done
			t.Fatal("both qualification runs must start before either finishes")
		}
	}
	close(release)
	<-done
	if !observed[auto.Capability] || !observed[chatgpt.Capability] {
		t.Fatalf("started profiles = %v", observed)
	}
	if jobs[0].result.Profile != auto.Capability || jobs[0].result.Probed != 1000 || jobs[0].err != nil || !errors.Is(jobs[1].err, chatgptError) {
		t.Fatalf("qualification results = %+v", jobs)
	}
}
