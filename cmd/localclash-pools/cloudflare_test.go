package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"localclash/internal/poolcontract"
)

func TestCFBlacklistPersistenceAndRecovery(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, poolcontract.Directory), 0700); err != nil {
		t.Fatal(err)
	}
	h, err := readCFHistory(dir)
	if err != nil || len(h.blocked()) != 0 {
		t.Fatal(h, err)
	}
	old := time.Now().Add(-time.Hour).UTC()
	inventory := map[string]bool{"a": true, "b": true, "c": true, "d": true}
	first := h.merge(inventory, map[string]cfMark{
		"a": {CheckedAt: old, Blocked: true}, "b": {CheckedAt: old, Blocked: true}, "c": {CheckedAt: old},
	}, 2)
	if err := writePoolJSON(cfPath(dir), first); err != nil {
		t.Fatal(err)
	}
	delete(inventory, "c")
	next := first.merge(inventory, map[string]cfMark{
		"a": {CheckedAt: time.Now().UTC()}, "d": {CheckedAt: time.Now().UTC(), Blocked: true},
	}, 1)
	// The minute reader sees only the completed snapshot, including after restart.
	loaded, err := readCFHistory(dir)
	if err != nil || !loaded.blocked()["a"] || loaded.blocked()["d"] {
		t.Fatal(loaded, err)
	}
	if err := writePoolJSON(cfPath(dir), next); err != nil {
		t.Fatal(err)
	}
	loaded, err = readCFHistory(dir)
	if err != nil || loaded.Blocked != 2 || loaded.Checked != 2 || loaded.Retried != 1 || len(loaded.Marks) != 3 || !loaded.blocked()["b"] || !loaded.blocked()["d"] || loaded.blocked()["a"] {
		t.Fatal(loaded, err)
	}
	if err := os.WriteFile(cfPath(dir), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := readCFHistory(dir); err == nil {
		t.Fatal("corrupt marks silently cleared")
	}
}

func TestCFIgnoreLegacyHistory(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Dir(cfPath(dir)), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfPath(dir), []byte(`{"marks":{"old":{"blocked":true},"good":{"blocked":false}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	h, err := readCFHistory(dir)
	if err != nil || len(h.Marks) != 0 {
		t.Fatal(h, err)
	}
}
