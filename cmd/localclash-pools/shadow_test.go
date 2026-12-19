package main

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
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

func TestFollowReconnectAndPolicyStop(t *testing.T) {
	dir := t.TempDir()
	calls := 0
	changed := errors.New("policy changed")
	err := reconnect(t.Context(), dir, func() error {
		if calls >= 2 {
			return changed
		}
		return nil
	}, func() error { calls++; return io.ErrUnexpectedEOF }, time.Millisecond)
	if !errors.Is(err, changed) || calls != 2 {
		t.Fatal(err, calls)
	}
	files, _ := filepath.Glob(filepath.Join(dir, "history", "*.jsonl"))
	if len(files) == 0 {
		t.Fatal("no history")
	}
	b, _ := os.ReadFile(files[0])
	if strings.Count(string(b), `"event":"gap"`) != 2 {
		t.Fatal(string(b))
	}
}
