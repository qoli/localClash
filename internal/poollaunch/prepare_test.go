package poollaunch

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"localclash/internal/localconfig"
	"localclash/internal/poolcontract"
	"localclash/internal/smartpolicy"
)

func TestPrepareLaunchesBothCountryStrategiesForStoredIntent(t *testing.T) {
	workspace := t.TempDir()
	worker := poolcontract.WorkerPath(workspace)
	if err := os.MkdirAll(filepath.Dir(worker), 0700); err != nil {
		t.Fatal(err)
	}
	argsPath := filepath.Join(workspace, "worker-args")
	t.Setenv("LOCALCLASH_TEST_WORKER_ARGS", argsPath)
	if err := os.WriteFile(worker, []byte("#!/bin/sh\ncat >/dev/null\nprintf '%s\\n' \"$@\" >\"$LOCALCLASH_TEST_WORKER_ARGS\"\nprintf '[]\\n'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	cfg := localconfig.Config{ProxyGroups: map[string]localconfig.ProxyGroup{
		"first":  {Capability: poolcontract.ChatGPTCapability, SmartPriority: []smartpolicy.Rule{{Label: "US", Pattern: "US", Factor: 5}}},
		"second": {Capability: poolcontract.ChatGPTCapability, SmartPriority: []smartpolicy.Rule{{Label: "TW", Pattern: "TW", Factor: 5}}},
		"legacy": {Capability: poolcontract.RetiredYouTubeBulkCapability},
	}}
	doc := map[string]any{"proxies": []any{map[string]any{"name": "exit", "type": "ss"}}}
	if _, err := Prepare(t.Context(), Options{Workspace: workspace, Core: "unused", Runtime: filepath.Join(workspace, "runtime")}, cfg, doc); err != nil {
		t.Fatal(err)
	}
	args, err := os.ReadFile(argsPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(args), poolcontract.ChatGPTUSCapability) || !strings.Contains(string(args), poolcontract.ChatGPTTWCapability) ||
		strings.Contains(string(args), poolcontract.ChatGPTCapability+"\n") || strings.Contains(string(args), poolcontract.RetiredYouTubeBulkCapability) {
		t.Fatalf("worker did not receive two independent profiles: %s", args)
	}
}

func TestPrepareRejectsRetiredYouTubePool(t *testing.T) {
	_, err := PrepareProfiles(t.Context(), Options{}, []string{"youtube.sustained-download.v1"}, nil)
	if err == nil || !strings.Contains(err.Error(), "unsupported proxy-group capability") {
		t.Fatalf("retired pool preparation = %v, want an explicit unsupported-capability error", err)
	}
}

func TestOnlyMatchingRecentSuccessfulPoolSkipsWorker(t *testing.T) {
	dir := t.TempDir()
	opts := Options{Workspace: dir, Runtime: filepath.Join(dir, "runtime"), Core: filepath.Join(dir, "core"), ReuseRecent: true}
	worker := poolcontract.WorkerPath(dir)
	doc := map[string]any{"proxies": []any{map[string]any{"name": "exit", "type": "ss"}}}
	input, err := poolcontract.FromSubscription(doc)
	if err != nil {
		t.Fatal(err)
	}
	pool, _ := poolcontract.Lookup(poolcontract.SMTPCapability)
	provider := filepath.Join(opts.Runtime, pool.Path(input.Revision))
	data, _, err := poolcontract.ProviderData(pool, input, []string{"exit"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	write := func(path string, data []byte) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0700); err != nil {
			t.Fatal(err)
		}
	}
	write(provider, data)
	write(opts.Core, []byte("core"))
	write(worker, []byte("#!/bin/sh\ncat >/dev/null\nprintf '[{\"profile\":\""+pool.Capability+"\",\"qualified_count\":1}]'\n"))
	run := func(want int) {
		t.Helper()
		results, err := PrepareProfiles(t.Context(), opts, []string{pool.Capability}, doc)
		if err != nil || len(results) != want {
			t.Fatalf("want %d fresh runs, got %+v %v", want, results, err)
		}
	}
	run(1)
	run(0)
	opts.Enhanced = true
	run(1)
	write(opts.Core, []byte("changed"))
	run(1)
	write(provider, []byte("corrupt"))
	run(1)
	write(provider, data)
	opts.ReuseRecent = false
	run(1)
}
