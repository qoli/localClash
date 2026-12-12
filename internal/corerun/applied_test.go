package corerun

import (
	"os"
	"path/filepath"
	"testing"
)

func TestAppliedIdentityTracksProviderBytesAndRejectsUnboundPaths(t *testing.T) {
	t.Setenv("SAFE_PATHS", "")
	t.Setenv("SKIP_SAFE_PATH_CHECK", "")
	dir := t.TempDir()
	config := filepath.Join(dir, "config.yaml")
	write := func(name, value string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("config.yaml", "proxy-providers:\n  local: {type: file, path: pool.yaml}\nrule-providers:\n  rules: {type: file, path: rule.yaml}\n")
	write("pool.yaml", "x")
	if providerIdentity(dir, config) != "" {
		t.Fatal("missing rules bound")
	}
	write("rule.yaml", "a")
	original := providerIdentity(dir, config)
	if original == "" {
		t.Fatal("valid materials not bound")
	}
	write("cache.db", "volatile")
	if providerIdentity(dir, config) != original {
		t.Fatal("database should not affect a no-op")
	}
	for _, name := range []string{"pool.yaml", "rule.yaml", "Country.mmdb"} {
		previous := providerIdentity(dir, config)
		write(name, "new")
		if providerIdentity(dir, config) == previous {
			t.Fatalf("ignored %s", name)
		}
	}
	write("config.yaml", "proxy-providers:\n  local: {type: file, path: ../pool.yaml}\n")
	if providerIdentity(dir, config) != "" {
		t.Fatal("escaped path accepted")
	}
}

func TestAlreadyAppliedRequiresLiveProcessAndVerifiedStart(t *testing.T) {
	t.Setenv("SAFE_PATHS", "")
	t.Setenv("SKIP_SAFE_PATH_CHECK", "")
	f := newSupervisedFixture(t)
	s := readSupervisionState(t, f.workDir)
	applied := func() bool { return AlreadyApplied(f.workDir, s.ConfigSHA256, s.CoreSHA256) }
	if !applied() || AlreadyApplied(f.workDir, "wrong", s.CoreSHA256) || AlreadyApplied(f.workDir, s.ConfigSHA256, "wrong") {
		t.Fatal("initial proof must match only the starting configuration and binary")
	}
	if err := os.Remove(appliedPath(s)); err != nil {
		t.Fatal(err)
	}
	if applied() {
		t.Fatal("previous installation without proof should refresh")
	}
	rememberApplied(s)
	model := filepath.Join(s.WorkDir, "Model.bin")
	if err := os.WriteFile(model, []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	if applied() {
		t.Fatal("model changes should force a refresh")
	}
	if err := os.Remove(model); err != nil {
		t.Fatal(err)
	}
	if !applied() {
		t.Fatal("restored materials should match")
	}
	f.table.remove(f.pid)
	if applied() {
		t.Fatal("stale running state must not permit a skip")
	}
}
