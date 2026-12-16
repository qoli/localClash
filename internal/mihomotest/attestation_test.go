package mihomotest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWriteReadAttestationAndPromoteConfig(t *testing.T) {
	dir := t.TempDir()
	candidate := filepath.Join(dir, "config.candidate.yaml")
	promoted := filepath.Join(dir, "config.yaml")
	attestationPath := filepath.Join(dir, "config-test-attestation.json")
	if err := os.WriteFile(candidate, []byte("mixed-port: 7890\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sha, err := ConfigSHA256(candidate)
	if err != nil {
		t.Fatal(err)
	}
	attestation := Attestation{
		Version:      attestationVersion,
		Config:       candidate,
		WorkDir:      dir,
		Core:         filepath.Join(dir, "lc-mihomo-meta"),
		ConfigSHA256: sha,
		Passed:       true,
		TestedAt:     "2026-06-01T00:00:00Z",
	}
	if err := WriteAttestation(attestationPath, attestation); err != nil {
		t.Fatal(err)
	}
	read, err := ReadAttestation(attestationPath)
	if err != nil {
		t.Fatal(err)
	}
	if read.ConfigSHA256 != sha {
		t.Fatalf("attestation sha = %q, want %q", read.ConfigSHA256, sha)
	}
	result, err := PromoteConfig(candidate, promoted, attestationPath)
	if err != nil {
		t.Fatal(err)
	}
	if result.ConfigSHA256 != sha || result.PromotedBytes == 0 {
		t.Fatalf("promote result = %+v", result)
	}
	if _, err := os.Stat(candidate); !os.IsNotExist(err) {
		t.Fatalf("candidate should be moved, err=%v", err)
	}
	if _, err := os.Stat(promoted); err != nil {
		t.Fatalf("promoted config missing: %v", err)
	}
}

func TestPromoteConfigRejectsHashMismatch(t *testing.T) {
	dir := t.TempDir()
	candidate := filepath.Join(dir, "config.candidate.yaml")
	promoted := filepath.Join(dir, "config.yaml")
	attestationPath := filepath.Join(dir, "config-test-attestation.json")
	if err := os.WriteFile(candidate, []byte("mixed-port: 7890\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := WriteAttestation(attestationPath, Attestation{
		Version:      attestationVersion,
		Config:       candidate,
		WorkDir:      dir,
		Core:         filepath.Join(dir, "lc-mihomo-meta"),
		ConfigSHA256: strings.Repeat("0", 64),
		Passed:       true,
		TestedAt:     "2026-06-01T00:00:00Z",
	}); err != nil {
		t.Fatal(err)
	}
	_, err := PromoteConfig(candidate, promoted, attestationPath)
	if err == nil || !strings.Contains(err.Error(), "config hash mismatch") {
		t.Fatalf("error = %v, want hash mismatch", err)
	}
	if _, err := os.Stat(candidate); err != nil {
		t.Fatalf("candidate should remain after failed promote: %v", err)
	}
}

func TestReuseTransactionBindsRuntimeInputs(t *testing.T) {
	dir := t.TempDir()
	work := filepath.Join(dir, "runtime")
	config := filepath.Join(work, "config.yaml")
	core := filepath.Join(dir, "lc-mihomo-meta")
	provider := filepath.Join(work, "providers", "nodes.yaml")
	writeTestFile(t, config, "mode: rule\n", 0o600)
	writeTestFile(t, core, "#!/bin/sh\necho 'Mihomo Meta test'\n", 0o755)
	writeTestFile(t, provider, "nodes-v1", 0o600)
	opts := TestOptions{ValidationOptions: ValidationOptions{CorePath: core, ConfigPath: config, WorkDir: work, BindRuntimeMaterials: true}, Record: true, PromotedConfigPath: config}
	result, err := Test(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	// Re-rendering equal bytes and changing the live cache do not affect the validated snapshot.
	writeTestFile(t, config, "mode: rule\n", 0o600)
	writeTestFile(t, filepath.Join(work, "cache.db"), "live-only", 0o600)
	writeTestFile(t, filepath.Join(work, "smart-endpoint.key"), "live-only-key", 0600)
	writeTestFile(t, filepath.Join(work, "smart-endpoint-history.json"), "live-only-state", 0600)
	if got, ok := ReuseTransactionTest(opts, result); !ok || !got.Cached || got.CacheHitMode != "update_transaction" {
		t.Fatal("identical inputs did not reuse the transaction")
	}
	t.Run("external material outside snapshot", func(t *testing.T) {
		t.Setenv("SAFE_PATHS", t.TempDir())
		if _, ok := ReuseTransactionTest(opts, result); ok {
			t.Fatal("reused with external material access")
		}
	})
	for _, path := range []string{provider, core, config, result.AttestationPath, result.CachePath} {
		original, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("changed"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, ok := ReuseTransactionTest(opts, result); ok {
			t.Errorf("reused after change to %s", path)
		}
		if err := os.WriteFile(path, original, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}
