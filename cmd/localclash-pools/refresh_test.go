package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"localclash/internal/mihomoapi"
	"localclash/internal/poolcontract"
)

func TestLivePoolTestsStartTogetherAndKeepTheirOwnSources(t *testing.T) {
	input, err := poolcontract.NewInput([]map[string]any{{"name": "exit", "type": "ss"}})
	if err != nil {
		t.Fatal(err)
	}
	var pools []poolcontract.Pool
	var config strings.Builder
	config.WriteString("proxy-groups:\n")
	want := make(map[string]bool)
	for _, id := range []string{poolcontract.ChatGPTUSCapability, poolcontract.ChatGPTTWCapability, poolcontract.SMTPCapability} {
		pool, ok := poolcontract.Lookup(id)
		if !ok {
			t.Fatal(id)
		}
		pools = append(pools, pool)
		group := "weights-" + pool.Provider
		config.WriteString("- name: " + group + "\n  type: smart\n  use: [" + pool.Provider + "]\n")
		want["/group/"+group+"/weights"] = true
	}

	// A long first test must not defer the next test's budget. Keep every
	// source open until all three have arrived, then fail discovery.
	arrived := make(chan string, len(pools))
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case arrived <- r.URL.Path:
		case <-r.Context().Done():
			return
		}
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()
	client, err := mihomoapi.New(server.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	client.HTTPClient = server.Client()
	live := &activeRuntime{client: client, workDir: t.TempDir()}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := rebuild(ctx, input, pools, live, []byte(config.String()), false)
		done <- err
	}()
	for len(want) > 0 {
		select {
		case path := <-arrived:
			if !want[path] {
				cancel()
				<-done
				t.Fatalf("unexpected or duplicate source %q", path)
			}
			delete(want, path)
		case <-ctx.Done():
			<-done
			t.Fatalf("live tests did not start concurrently, missing %v", want)
		case err := <-done:
			t.Fatalf("qualification returned before all tests started: %v", err)
		}
	}
	close(release)
	err = <-done
	for _, pool := range pools {
		if err == nil || !strings.Contains(err.Error(), pool.Provider+":") {
			t.Fatalf("missing failure for %s: %v", pool.Provider, err)
		}
		if _, err := os.Stat(filepath.Join(live.workDir, pool.Path(input.Revision))); !os.IsNotExist(err) {
			t.Fatalf("failed discovery must not publish %s: %v", pool.Provider, err)
		}
	}
}
