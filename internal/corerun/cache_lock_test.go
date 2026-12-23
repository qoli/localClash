//go:build linux || darwin

package corerun

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestWatchdogRefusesBusyCacheWithoutConsumingRetry(t *testing.T) {
	f := newSupervisedFixture(t)
	f.crash(f.pid)
	path := filepath.Join(f.workDir, "cache.db")
	if err := os.WriteFile(path, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if err = syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	blocked := checkSupervisionAt(t, f.workDir, now)
	if blocked.Reason != "runtime_cache_unavailable" || readSupervisionState(t, f.workDir).Attempts != 0 {
		t.Fatalf("while busy: %+v", blocked)
	}
	if err = file.Close(); err != nil {
		t.Fatal(err)
	}
	result := checkSupervisionAt(t, f.workDir, now.Add(time.Second))
	defer f.crash(result.PID)
	if result.Action != "recovered" || result.Attempt != 1 {
		t.Fatalf("after release: %+v", result)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "fixture" {
		t.Fatal("cache content changed")
	}
}
