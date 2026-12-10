package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"localclash/internal/appinit"
	"localclash/internal/coredownload"
	"localclash/internal/runtimeprofile"
)

func TestRuntimeToolsReadExternalCoreSelection(t *testing.T) {
	for _, cores := range [][2]string{{"meta", "smart"}, {"smart", "meta"}} {
		t.Run(cores[0]+"_to_"+cores[1], func(t *testing.T) {
			dir := t.TempDir()
			profile := filepath.Join(dir, runtimeprofile.DefaultPath)
			initial, err := runtimeprofile.Configure(profile, "normal", cores[0])
			if err != nil {
				t.Fatal(err)
			}
			config := filepath.Join(dir, ".runtime", "mihomo", "config.yaml")
			writeMCPFile(t, config, "rules: []\n")
			server := NewServerWithState(appinit.RuntimeState{Paths: appinit.RuntimePaths{
				WorkspaceRoot: dir, RuntimeProfilePath: profile,
				CorePath:        filepath.Join(dir, initial.CorePath),
				GeneratedConfig: config, MihomoRuntimeDir: filepath.Dir(config),
			}})
			selected, err := runtimeprofile.Configure(profile, "", cores[1])
			if err != nil {
				t.Fatal(err)
			}
			status, err := server.callRuntimeStatus(json.RawMessage(`{}`))
			if err != nil {
				t.Fatal(err)
			}
			content := marshalToolResult(t, status).StructuredContent.(map[string]any)
			if content["selected_core"] != cores[1] {
				t.Fatalf("runtime_status uses stale selection: %+v", content)
			}
			// Validation fails before any process is started or stopped. Its
			// diagnostic proves both lifecycle tools invoked the new binary.
			core := filepath.Join(dir, selected.CorePath)
			if err := os.MkdirAll(filepath.Dir(core), 0o755); err != nil {
				t.Fatal(err)
			}
			writeTestExecutable(t, core, "#!/bin/sh\nif [ \"$1\" = -v ]; then echo Mihomo-test; exit 0; fi\necho selected-"+cores[1]+"-rejected\nexit 1\n")
			for _, entry := range []struct {
				call func(context.Context, json.RawMessage) (toolResult, error)
				args string
			}{
				{server.callRunRuntimeSync, `{"force_config_test":true}`},
				{server.callRestartRuntimeSync, `{"strategy":"process_restart","force_config_test":true}`},
			} {
				result, err := entry.call(context.Background(), json.RawMessage(entry.args))
				if err != nil {
					t.Fatal(err)
				}
				data, err := json.Marshal(result.StructuredContent)
				if err != nil || !strings.Contains(string(data), "selected-"+cores[1]+"-rejected") {
					t.Fatalf("lifecycle tool did not validate selected core: %s, %v", data, err)
				}
			}
		})
	}
}

func TestRuntimeStatusDoesNotCreateMissingSelection(t *testing.T) {
	profile := filepath.Join(t.TempDir(), runtimeprofile.DefaultPath)
	server := NewServerWithState(appinit.RuntimeState{Paths: appinit.RuntimePaths{RuntimeProfilePath: profile}})
	if _, err := server.callRuntimeStatus(json.RawMessage(`{}`)); !os.IsNotExist(err) {
		t.Fatalf("missing profile error = %v", err)
	}
	if _, err := os.Stat(profile); !os.IsNotExist(err) {
		t.Fatalf("status created missing profile: %v", err)
	}
}

func TestConfigConfigureDownloadFailurePreservesProfileAndServerCore(t *testing.T) {
	dir := t.TempDir()
	profile := filepath.Join(dir, runtimeprofile.DefaultPath)
	old := `{"version":2,"mode":"router","core":"meta"}`
	writeMCPFile(t, profile, old)
	before, err := os.ReadFile(profile)
	if err != nil {
		t.Fatal(err)
	}
	oldCore := filepath.Join(dir, runtimeprofile.MetaCorePath)
	writeMCPFile(t, oldCore, "working")
	server := NewServerWithState(appinit.RuntimeState{Paths: appinit.RuntimePaths{
		WorkspaceRoot: dir, RuntimeProfilePath: profile, CorePath: oldCore,
	}})
	wantErr := errors.New("selected download failed")
	server.downloadCore = func(_ context.Context, opts coredownload.Options) ([]coredownload.Result, error) {
		if opts.Flavor != coredownload.FlavorSmart {
			t.Fatalf("requested %q instead of smart", opts.Flavor)
		}
		return nil, wantErr
	}
	_, err = server.callConfigConfigure(context.Background(), json.RawMessage(`{"core":"smart"}`))
	if !errors.Is(err, wantErr) {
		t.Fatalf("error=%v", err)
	}
	if got, _ := os.ReadFile(profile); string(got) != string(before) || server.state.Paths.CorePath != oldCore {
		t.Fatalf("selection changed on acquisition failure: profile=%s state=%s", got, server.state.Paths.CorePath)
	}
	if got, _ := os.ReadFile(oldCore); string(got) != "working" {
		t.Fatalf("old binary changed: %q", got)
	}
}
