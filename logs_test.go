package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"localclash/internal/smartobserve"
)

func TestLogObservationFlagsDoNotBootstrapRuntime(t *testing.T) {
	for _, args := range [][]string{
		{"logs", "observations", "--since", "2026-12-05T00:00:00+08:00", "--until", "2026-12-05T00:00:00+08:00"},
		{"logs", "observations", "--since", "2026-12-05T01:00:00+08:00", "--until", "2026-12-05T00:00:00+08:00"},
	} {
		if err := run(args); err == nil || !strings.Contains(err.Error(), "until must be after since") {
			t.Fatalf("args=%v err=%v", args, err)
		}
	}
	if err := run([]string{"logs", "collect", "--observe-interval", "0"}); err == nil || !strings.Contains(err.Error(), "interval") {
		t.Fatalf("invalid interval=%v", err)
	}
	for _, value := range []string{"0", "-1h"} {
		if err := run([]string{"logs", "observations", "--reward-half-life", value}); err == nil || !strings.Contains(err.Error(), "reward half-life must be positive") {
			t.Fatalf("invalid half-life %s=%v", value, err)
		}
	}
}

func TestShadowReplayCLIRejectsMissingClocksWithoutBootstrap(t *testing.T) {
	workdir := filepath.Join(t.TempDir(), "uninitialized")
	t.Setenv("LOCALCLASH_WORKDIR", workdir)
	for _, args := range [][]string{
		{"logs", "replay-quality"},
		{"logs", "replay-fallbacks"},
		{"logs", "replay-pools"},
		{"logs", "replay-pools", "--archive-dir", t.TempDir()},
		{"logs", "replay-fallbacks", "--archive-dir", t.TempDir(), "--since", "2026-12-10T08:01:00Z", "--until", "2026-12-10T08:00:00Z"},
		{"logs", "replay-rewards", "--archive-dir", t.TempDir(), "--compare-coverage"},
		{"logs", "replay-rewards", "--archive-dir", t.TempDir(), "--compare-coverage", "--since", "2026-12-10T08:00:00Z", "--until", "2026-12-10T08:01:00Z", "--reconstruct"},
		{"logs", "replay-quality", "--archive-dir", t.TempDir(), "--since", "2026-12-10T08:00:00Z", "--until", "2026-12-10T08:00:00Z"},
	} {
		if err := run(args); err == nil {
			t.Fatal("invalid shadow replay accepted")
		}
	}
	if _, err := os.Stat(workdir); !os.IsNotExist(err) {
		t.Fatal("shadow replay bootstrapped runtime")
	}
}

func TestLogStorageCLIReadAndPersistWithoutStartingRuntime(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "observations")
	if err := runLogs([]string{"storage", "--output-dir", dir, "--json"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("reading defaults created runtime state")
	}
	for _, value := range []string{"true", "false"} {
		if err := runLogs([]string{"storage", "--output-dir", dir, "--developer-raw", value, "--json"}); err != nil {
			t.Fatal(err)
		}
		p, err := smartobserve.ReadStoragePolicy(dir)
		if err != nil || p.DeveloperRaw != (value == "true") {
			t.Fatalf("policy readback: %+v %v", p, err)
		}
	}
	for _, value := range []string{"1", "unknown"} {
		if err := runLogs([]string{"storage", "--output-dir", dir, "--developer-raw", value}); err == nil {
			t.Fatal("invalid mode accepted")
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "observations.db")); !os.IsNotExist(err) {
		t.Fatal("storage settings started observation runtime")
	}
}

func TestLogStorageHonorsWorkdirWhenCalledOutsideWorkspace(t *testing.T) {
	workdir, caller := t.TempDir(), t.TempDir()
	t.Chdir(caller)
	t.Setenv("LOCALCLASH_WORKDIR", workdir)
	if err := run([]string{"logs", "storage", "--developer-raw", "true", "--json"}); err != nil {
		t.Fatal(err)
	}
	p, err := smartobserve.ReadStoragePolicy(filepath.Join(workdir, ".runtime", "observations", "smart"))
	if err != nil || !p.DeveloperRaw || p.Budget() != 15<<30 {
		t.Fatalf("wrong workspace: %+v %v", p, err)
	}
	if _, err := os.Stat(filepath.Join(caller, ".runtime")); !os.IsNotExist(err) {
		t.Fatal("logs command wrote into the helper working directory")
	}
}

func TestExternalRewardCLIRejectsInvalidModeBeforeStartingCollection(t *testing.T) {
	for _, args := range [][]string{
		{"logs", "collect", "--external-rewards", "unknown"},
	} {
		if err := run(args); err == nil || !strings.Contains(err.Error(), "apply, observe or off") {
			t.Fatalf("unsafe mode %v: %v", args, err)
		}
	}
}

func TestLogExportCLIValidatesWindowAndChecksWithoutBootstrap(t *testing.T) {
	workdir := filepath.Join(t.TempDir(), "uninitialized")
	t.Setenv("LOCALCLASH_WORKDIR", workdir)
	for _, value := range []string{"0", "-1h", "12h1s", "24h"} {
		if err := run([]string{"logs", "export", "--window", value}); err == nil || !strings.Contains(err.Error(), "at most 12h") {
			t.Fatalf("invalid window %s accepted: %v", value, err)
		}
	}
	if err := run([]string{"logs", "export", "--check", "--json"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(workdir); !os.IsNotExist(err) {
		t.Fatal("capability check bootstrapped runtime")
	}
}
