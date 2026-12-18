package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestShadowCommandsFailClosed(t *testing.T) {
	runtime := filepath.Join(t.TempDir(), "mihomo")
	if err := os.Mkdir(runtime, 0700); err != nil {
		t.Fatal(err)
	}
	policy := filepath.Join(t.TempDir(), "policy.json")
	if err := os.WriteFile(policy, []byte(`{"enabled":false,"hosts":["github.com"]}`), 0600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"shadow-run", "--runtime", runtime}, {"shadow-run", "--runtime", runtime, "--policy", policy}, {"shadow-run", "--runtime", "."}, {"shadow-report", "--runtime", runtime}} {
		if err := run(t.Context(), args); err == nil {
			t.Fatal(args)
		}
	}
	if _, err := os.Stat(runtime + "-shadow-traffic"); !os.IsNotExist(err) {
		t.Fatal("unexpected state write")
	}
}
