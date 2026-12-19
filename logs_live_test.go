//go:build linux || darwin

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"localclash/internal/smartexternal"
	"localclash/internal/smartobserve"
)

func TestMemoryCollectorIsolation(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(home, "observations")
	dir, archive := filepath.Join(root, "smart"), filepath.Join(root, "archive")
	config := filepath.Join(home, "config.yaml")
	var accepted atomic.Int64
	var sequence atomic.Uint64
	var scoring atomic.Bool
	scoring.Store(true)
	var revision atomic.Uint64
	h := http.NewServeMux()
	h.HandleFunc("/logs", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("level") != "debug" {
			t.Error("stream level changed")
		}
		tick := time.NewTicker(20 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-r.Context().Done():
				return
			case now := <-tick.C:
				if scoring.Load() {
					seq := sequence.Add(1)
					e := smartobserve.Event{SchemaVersion: 1, Event: "traffic_sample", CoreVersion: "test-core", At: now, SourceIP: "192.0.2.10", Destination: "release-assets.githubusercontent.com", Network: "tcp", AddressFamily: "ipv4", Traffic: &smartobserve.TrafficSample{RuntimeID: "runtime", ConfigurationID: "config", BatchSequence: seq, PartCount: 1, Chains: []string{"exit", "smart"}, Windows: []smartobserve.TrafficWindow{{Sequence: seq, Start: now.Add(-time.Second), At: now, Duration: "1s", Connections: 1, Download: 2000000, FirstFlow: seq, LastFlow: seq}}}}
					b, _ := json.Marshal(e)
					json.NewEncoder(w).Encode(map[string]string{"type": "debug", "payload": smartobserve.TrafficPrefix + string(b)})
				}
				fmt.Fprintln(w, `{"type":"debug","payload":"[DNS] developer-only token=privatekey"}`)
				w.(http.Flusher).Flush()
			}
		}
	})
	h.HandleFunc(smartexternal.Path, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "PUT" {
			var snap smartexternal.Snapshot
			if err := json.NewDecoder(r.Body).Decode(&snap); err != nil {
				t.Error(err)
			}
			revision.Store(snap.Revision)
			for _, e := range snap.Entries {
				if e.Points > 0 {
					accepted.Add(1)
					break
				}
			}
		}
		json.NewEncoder(w).Encode(smartexternal.Status{SchemaVersion: 1, Identity: smartexternal.Identity{RuntimeID: "runtime", ConfigurationID: "config", CoreVersion: "test-core"}, Mode: "apply", Model: smartexternal.RelativeModel, Applied: true, SupportedModels: []string{smartexternal.RelativeModel}, Revision: revision.Load()})
	})
	server := httptest.NewServer(h)
	defer server.Close()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.WriteFile(config, []byte("external-controller: "+strings.TrimPrefix(server.URL, "http://")+"\nsecret: private\n"), 0600))
	wait := func(cond func() bool) {
		t.Helper()
		until := time.Now().Add(8 * time.Second)
		for !cond() {
			if time.Now().After(until) {
				t.Fatalf("timeout after %d revisions and %d positive snapshots", revision.Load(), accepted.Load())
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	start := func() func() {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- collectLive(ctx, config, dir, archive, "apply", 150*time.Millisecond) }()
		return func() {
			cancel()
			select {
			case err := <-done:
				must(err)
			case <-time.After(5 * time.Second):
				t.Fatal("stop timeout")
			}
		}
	}
	stop := start()
	defer func() { stop() }()
	status := func() liveStatus { var s liveStatus; must(readCollector(dir, "status", &s)); return s }
	wait(func() bool { return accepted.Load() >= 2 })
	if _, e := os.Stat(root); !os.IsNotExist(e) {
		t.Fatal("ordinary scoring created observation storage")
	}
	if status().LastSuccess == nil {
		t.Fatal("no ACK")
	}
	var advice smartobserve.AdviceResult
	must(readCollector(dir, "rewards", &advice))
	if len(advice.BandwidthRows) == 0 {
		t.Fatal("empty RAM advice")
	}
	if _, _, e := smartobserve.ListenLive(dir); e == nil {
		t.Fatal("duplicate collector allowed")
	}
	set := func(v bool) {
		must(smartobserve.WriteStoragePolicy(dir, smartobserve.StoragePolicy{SchemaVersion: 1, DeveloperRaw: v, NormalBudget: smartobserve.DefaultStorageBudget}))
	}
	set(true)
	wait(func() bool { return status().Effective })
	raw := func() string {
		files, _ := filepath.Glob(archive + "/mihomo-*.jsonl")
		var b strings.Builder
		for _, f := range files {
			v, e := os.ReadFile(f)
			must(e)
			b.Write(v)
		}
		return b.String()
	}
	wait(func() bool { return strings.Contains(raw(), "developer-only") })
	if strings.Contains(raw(), "privatekey") {
		t.Fatal("Dev secret leak")
	}
	set(false)
	wait(func() bool { return !status().Effective })
	before := raw()
	at := accepted.Load()
	wait(func() bool { return accepted.Load() > at+1 })
	if before == "" || before != raw() {
		t.Fatal("disabled mode deleted or appended Dev logs")
	}
	stop()
	stop = func() {}
	scoring.Store(false)
	must(os.Rename(root, root+".retained"))
	must(os.Symlink(filepath.Join(home, "unmounted"), root))
	stop = start()
	rev := revision.Load()
	wait(func() bool { return revision.Load() > rev })
	if s := status(); s.Bytes != 0 || s.State != "warming" {
		t.Fatalf("restart recovered stale evidence: %+v", s)
	}
	scoring.Store(true)
	at = accepted.Load()
	wait(func() bool { return accepted.Load() > at })
	if _, e := os.Stat(root); !os.IsNotExist(e) {
		t.Fatal("missing storage was recreated")
	}
}
