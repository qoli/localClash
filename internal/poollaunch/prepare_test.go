package poollaunch

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"localclash/internal/capability"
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
		strings.Contains(string(args), poolcontract.ChatGPTCapability+"\n") {
		t.Fatalf("worker did not receive two independent profiles: %s", args)
	}
}

func TestPrepareStreamsMediaTimingWhileWorkerStillRuns(t *testing.T) {
	workspace := t.TempDir()
	worker := poolcontract.WorkerPath(workspace)
	if err := os.MkdirAll(filepath.Dir(worker), 0700); err != nil {
		t.Fatal(err)
	}
	release := filepath.Join(workspace, "release")
	t.Setenv("LOCALCLASH_TEST_WORKER_RELEASE", release)
	script := "#!/bin/sh\ncat >/dev/null\nprintf '%s\\n' '{\"event\":\"youtube_probe_timing\",\"candidate\":\"test-exit\",\"step\":{\"stage\":\"watch\",\"duration_ms\":4,\"outcome\":\"ok\"}}' >&2\nwhile [ ! -e \"$LOCALCLASH_TEST_WORKER_RELEASE\" ]; do sleep 0.01; done\nprintf '[]\\n'\n"
	if err := os.WriteFile(worker, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	defer writer.Close()
	previous := os.Stderr
	os.Stderr = writer
	defer func() { os.Stderr = previous }()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := PrepareProfiles(ctx, Options{Workspace: workspace, Core: "unused", Runtime: filepath.Join(workspace, "runtime")},
			[]string{poolcontract.BulkCapability}, map[string]any{"proxies": []any{map[string]any{"name": "exit", "type": "ss"}}})
		done <- err
	}()
	received := make(chan error, 1)
	go func() {
		var event capability.YouTubeProbeTiming
		err := json.NewDecoder(reader).Decode(&event)
		if err == nil && (event.Event != capability.YouTubeProbeTimingEvent || event.Step.Stage != "watch") {
			err = fmt.Errorf("unexpected media timing: %+v", event)
		}
		received <- err
	}()
	select {
	case err := <-received:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("media timing was held until worker completion")
	}
	select {
	case err := <-done:
		t.Fatalf("worker completed before release: %v", err)
	default:
	}
	if err := os.WriteFile(release, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
