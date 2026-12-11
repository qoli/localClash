package logarchive

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func fullRawArchive(t *testing.T) (*archive, map[string][]byte) {
	t.Helper()
	dir := t.TempDir()
	a, err := openPolicyArchive(dir, time.Now(), nil, 2<<20, Window)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 40; i++ {
		if err := a.append(Record{ReceivedAt: time.Now().UTC(), Kind: "log", Message: strings.Repeat("x", 30<<10)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.close(); err != nil {
		t.Fatal(err)
	}
	before := map[string][]byte{}
	paths, err := filepath.Glob(filepath.Join(dir, "mihomo-*.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		before[path] = data
	}
	if a.used() <= 1<<20 {
		t.Fatal("fixture does not exceed revised reservation")
	}
	return a, before
}

func assertRawArchiveUnchanged(t *testing.T, dir string, before map[string][]byte) {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(dir, "mihomo-*.jsonl"))
	if err != nil || len(paths) != len(before) {
		t.Fatal("archive files were removed", paths, err)
	}
	for path, data := range before {
		after, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(data, after) {
			t.Fatal("retained source changed", path, err)
		}
	}
}

func TestRepartitionedRawBudgetPreservesExistingSourceOnOpen(t *testing.T) {
	a, before := fullRawArchive(t)
	consumed := 0
	_, err := openRetainingPolicyArchive(a.dir, time.Now(), func(string) error { consumed++; return nil }, 1<<20, Window, true)
	if err == nil || !strings.Contains(err.Error(), "source files preserved") {
		t.Fatal("repartitioned archive silently evicted retained raw", err)
	}
	if consumed != 0 {
		t.Fatal("migration tried to retire unexpired source")
	}
	assertRawArchiveUnchanged(t, a.dir, before)
	// Restoring enough space reopens the same archive without reconstruction.
	reopened, err := openRetainingPolicyArchive(a.dir, time.Now(), nil, 2<<20, Window, true)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.close()
	assertRawArchiveUnchanged(t, a.dir, before)
}

func TestRawReservationShrinkDoesNotEvictExistingEvidence(t *testing.T) {
	a, before := fullRawArchive(t)
	if err := writeArchiveMode(a.dir, true); err != nil {
		t.Fatal(err)
	}
	oldBudget := a.budget
	err := a.applyStoragePolicy(true, StoragePolicy{Budget: 1 << 20, Window: Window, KeepRaw: true})
	if err == nil || a.budget != oldBudget {
		t.Fatal("failed reallocation changed active policy", err)
	}
	if raw, err := readArchiveMode(a.dir); err != nil || !raw {
		t.Fatal("failed reallocation changed developer mode", err)
	}
	assertRawArchiveUnchanged(t, a.dir, before)
}
