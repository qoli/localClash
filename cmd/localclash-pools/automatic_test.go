package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"localclash/internal/mihomoapi"
	"localclash/internal/poolcontract"
	"localclash/internal/poolprepare"
	"localclash/internal/runtimesupervision"
)

func TestSampleAutomaticRequiresActiveAbsoluteRuntime(t *testing.T) {
	for _, args := range [][]string{
		{"sample-automatic"},
		{"sample-automatic", "--runtime", "relative"},
		{"sample-automatic", "--runtime", t.TempDir(), "extra"},
	} {
		if err := run(t.Context(), args); err == nil || !strings.Contains(err.Error(), "absolute --runtime") {
			t.Fatal(args, err)
		}
	}
	dir := t.TempDir()
	if err := run(t.Context(), []string{"sample-automatic", "--runtime", dir}); err == nil {
		t.Fatal("collected samples without a running generation")
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatal("sampling modified the runtime directory", err)
	}
}

func TestAutomaticWatchPublicationAndRollback(t *testing.T) {
	if defaultPeriod != "15m" || poolprepare.DefaultTestDuration != 10*time.Minute || automaticPeriod != time.Minute {
		t.Fatal("communication budget or schedule default changed")
	}
	pool := poolcontract.Automatic()
	if _, ok := poolcontract.Lookup(pool.Capability); ok || slices.Contains(poolcontract.All(), pool) {
		t.Fatal("automatic selection sent to service testing")
	}
	input, err := poolcontract.NewInput([]map[string]any{{"name": "A", "type": "http"}, {"name": "B", "type": "http"}})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := poolcontract.SeedAutomatic(dir, input); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, pool.Path(input.Revision))
	var reads atomic.Int32
	var writes atomic.Int32
	var freeze atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != providerPath(pool) {
			writes.Add(1)
			http.Error(w, "unexpected write", http.StatusBadRequest)
			return
		}
		data, err := os.ReadFile(path)
		if err != nil {
			http.Error(w, "file", 500)
			return
		}
		if reads.Add(1) <= 2 {
			data, _, _ = poolcontract.ProviderData(pool, input, nil, nil)
		}
		if freeze.Load() {
			data, _, _ = poolcontract.ProviderData(pool, input, []string{"A"}, nil)
		}
		_, _ = w.Write(data)
	}))
	defer server.Close()
	client, err := mihomoapi.New(strings.TrimPrefix(server.URL, "http://"), "")
	if err != nil {
		t.Fatal(err)
	}
	client.HTTPClient = server.Client()
	live := activeRuntime{workDir: dir, client: client}
	update := func(ctx context.Context, names ...string) error {
		data, expected, err := poolcontract.ProviderData(pool, input, names, nil)
		if err != nil {
			t.Fatal(err)
		}
		return live.publishProvider(ctx, pool, path, data, expected, nil)
	}
	if err := update(t.Context(), "A"); err != nil {
		t.Fatal(err)
	}
	if reads.Load() < 3 {
		t.Fatal("watcher readback was not awaited")
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := poolcontract.SeedAutomatic(dir, input); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(path); !bytes.Equal(data, before) {
		t.Fatal("a restart discarded the same-revision snapshot")
	}
	freeze.Store(true)
	ctx, cancel := context.WithTimeout(t.Context(), 240*time.Millisecond)
	defer cancel()
	if err := update(ctx, "B"); err == nil {
		t.Fatal("accepted a watcher membership mismatch")
	}
	if data, _ := os.ReadFile(path); !bytes.Equal(data, before) {
		t.Fatal("same-revision snapshot was not restored")
	}
	freeze.Store(false)
	if err := update(t.Context()); err != nil {
		t.Fatal(err)
	}
	doc, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var result struct {
		Proxies []struct{ Name string }
		Version int `json:"x-localclash-qualification-version"`
	}
	if err := json.Unmarshal(doc, &result); err != nil || result.Version != pool.QualificationVersion || len(result.Proxies) != 1 || result.Proxies[0].Name != poolcontract.RejectName {
		t.Fatalf("empty seed = %s, error=%v", doc, err)
	}
	if writes.Load() != 0 {
		t.Fatal("a PUT raced the file watcher")
	}
}

func TestAutomaticDoesNotPublishAcrossRuntimeChanges(t *testing.T) {
	before := runtimesupervision.State{PID: 101, BootID: "boot", CoreSHA256: "a", ConfigSHA256: "b"}
	after := before
	after.PID++
	if err := verifyPoolInputs(before, after, nil, poolcontract.Automatic(), ""); err == nil {
		t.Fatal("accepted observations from a previous runtime")
	}
	after = before
	after.ConfigSHA256 = "new"
	if err := verifyPoolInputs(before, after, nil, poolcontract.Automatic(), ""); err == nil {
		t.Fatal("accepted observations from a previous config")
	}
}
