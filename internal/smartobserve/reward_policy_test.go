package smartobserve

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"localclash/internal/mihomoapi"
	"localclash/internal/smartexternal"
)

type policyController struct {
	mu           sync.Mutex
	status       smartexternal.Status
	snapshots    []smartexternal.Snapshot
	extended     bool
	beforeRead   func()
	wrongAck     bool
	policyReload int
}

func newPolicyController(t *testing.T, home string, extended bool) (*policyController, *mihomoapi.Client, string) {
	t.Helper()
	c := &policyController{extended: extended, status: smartexternal.Status{SchemaVersion: 1, Model: smartexternal.Model, Mode: "observe", Identity: rewardIdentity(), SupportedModels: []string{smartexternal.Model, smartexternal.RelativeModel}}}
	c.status.CoreVersion = "test-core"
	if extended {
		c.status.SnapshotMode, c.status.Applied = "none", true
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && c.beforeRead != nil {
			c.beforeRead()
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		if r.URL.Path == smartexternal.Path+"/policy/reload" && c.extended {
			c.policyReload++
			enabled, _, err := readRewardPolicy(home)
			if err != nil {
				t.Error(err)
			}
			c.status.Applied = enabled
			_ = json.NewEncoder(w).Encode(map[string]any{"applied": enabled, "snapshot_revision": c.status.Revision})
			return
		}
		if r.URL.Path != smartexternal.Path {
			t.Errorf("original snapshot API should suffice: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		if r.Method == http.MethodPut {
			var snapshot smartexternal.Snapshot
			if err := json.NewDecoder(r.Body).Decode(&snapshot); err != nil {
				t.Error(err)
			}
			if snapshot.Identity != c.status.Identity || snapshot.BaseRevision != c.status.Revision || snapshot.Revision != c.status.Revision+1 {
				http.Error(w, "stale identity or revision", http.StatusConflict)
				return
			}
			if !((snapshot.Mode == "apply" && snapshot.Model == smartexternal.RelativeModel) || (snapshot.Mode == "observe" && snapshot.Model == smartexternal.Model)) {
				t.Errorf("invalid mode/model: %+v", snapshot)
			}
			c.snapshots = append(c.snapshots, snapshot)
			c.status.Model, c.status.Mode, c.status.Revision, c.status.AsOf = snapshot.Model, snapshot.Mode, snapshot.Revision, snapshot.AsOf
			c.status.RequestPolicyVersion = ""
			if snapshot.RequestPolicy != nil {
				c.status.RequestPolicyVersion = snapshot.RequestPolicy.Version
			}
			if c.extended {
				c.status.SnapshotMode = snapshot.Mode
			} else {
				c.status.Applied = snapshot.Mode == "apply"
			}
		}
		status := c.status
		if c.wrongAck && r.Method == http.MethodPut {
			status.Revision--
		}
		_ = json.NewEncoder(w).Encode(status)
	}))
	t.Cleanup(server.Close)
	config := filepath.Join(home, "config.yaml")
	if err := os.WriteFile(config, []byte("external-controller: "+strings.TrimPrefix(server.URL, "http://")+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	client, err := mihomoapi.New(server.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	return c, client, config
}

func (c *policyController) view() (smartexternal.Status, []smartexternal.Snapshot, int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.status, append([]smartexternal.Snapshot(nil), c.snapshots...), c.policyReload
}

func TestRewardPolicyOfflinePreferenceSurvives(t *testing.T) {
	home := t.TempDir()
	config := filepath.Join(home, "missing.yaml")
	status, err := ExternalRewardPolicy(context.Background(), home, config, nil)
	if err != nil || !status.Configured || status.Applied != nil || status.Runtime != "unavailable" {
		t.Fatalf("default: %+v %v", status, err)
	}
	off := false
	status, err = ExternalRewardPolicy(context.Background(), home, config, &off)
	if err != nil || status.Configured || status.Applied != nil {
		t.Fatalf("offline write: %+v %v", status, err)
	}
	status, err = ExternalRewardPolicy(context.Background(), home, config, nil)
	if err != nil || status.Configured {
		t.Fatalf("preference lost: %+v %v", status, err)
	}
}

func TestRewardPolicyUsesExistingSnapshotAPI(t *testing.T) {
	for _, tc := range []struct {
		name                                                string
		extended, supportsRequestPolicy, supportsEndpointID bool
	}{
		{name: "original"},
		{name: "published_extra_gate", extended: true},
		{name: "request_purpose", extended: true, supportsRequestPolicy: true},
		{name: "endpoint_history", extended: true, supportsRequestPolicy: true, supportsEndpointID: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			controller, _, config := newPolicyController(t, home, tc.extended)
			controller.mu.Lock()
			controller.status.SupportsRequestPolicy = tc.supportsRequestPolicy
			controller.status.SupportsEndpointID = tc.supportsEndpointID
			controller.mu.Unlock()
			read := func(value *bool) RewardPolicyStatus {
				t.Helper()
				status, err := ExternalRewardPolicy(context.Background(), home, config, value)
				if err != nil {
					t.Fatal(err)
				}
				return status
			}
			if got := read(nil); !got.Configured || got.Applied == nil || *got.Applied || got.Runtime != "ready" {
				t.Fatalf("reading a preference must not imply or enable a snapshot: %+v", got)
			}
			if _, snapshots, _ := controller.view(); len(snapshots) != 0 {
				t.Fatal("read published a snapshot")
			}
			for _, enabled := range []bool{true, false, true} {
				got := read(&enabled)
				if got.Configured != enabled || got.Applied == nil || *got.Applied != enabled || got.Runtime != "ready" {
					t.Fatalf("switch %v: %+v", enabled, got)
				}
				stored, _, err := readRewardPolicy(home)
				if err != nil || stored != enabled {
					t.Fatalf("durable setting: %v %v", stored, err)
				}
				_, before, _ := controller.view()
				read(&enabled)
				if _, after, _ := controller.view(); len(after) != len(before) {
					t.Fatal("same setting needlessly replaced bandwidth evidence")
				}
			}
			_, snapshots, reloads := controller.view()
			if len(snapshots) != 3 || snapshots[1].Mode != "observe" || snapshots[2].Mode != "apply" {
				t.Fatalf("mode transitions: %+v", snapshots)
			}
			for _, snapshot := range snapshots {
				if snapshot.EndpointMode != tc.supportsEndpointID {
					t.Fatal("mode switch changed negotiated endpoint support")
				}
				if tc.supportsRequestPolicy && snapshot.Mode == "apply" {
					if snapshot.RequestPolicy == nil || snapshot.RequestPolicy.Version != smartexternal.RequestPolicyVersion {
						t.Fatalf("apply switch did not publish the supported request policy: %+v", snapshot)
					}
				} else if snapshot.RequestPolicy != nil {
					t.Fatalf("request policy sent outside a supporting apply snapshot: %+v", snapshot)
				}
			}
			if !tc.extended && reloads != 0 {
				t.Fatal("original Smart required the added endpoint")
			}
		})
	}
}

func TestRewardPublisherHonorsSavedPolicyAcrossPublicationsAndRestart(t *testing.T) {
	home, dir := t.TempDir(), t.TempDir()
	controller, client, config := newPolicyController(t, home, false)
	w := trafficWindow(t, 1, 0, 20_000_000)
	appendTraffic(t, dir, scopedRewardPart(t, 1, 0, 1, "192.0.2.10", "www.figma.com", "tcp", "config", w))
	publisher := &RewardPublisher{Mode: "apply", PolicyHome: home}
	for _, enabled := range []bool{false, true, false} {
		if _, err := ExternalRewardPolicy(context.Background(), home, config, &enabled); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 2; i++ {
			got := publisher.Publish(context.Background(), client, dir, w.At)
			_, snapshots, _ := controller.view()
			if got.State != "published" || got.Applied != enabled || len(snapshots[len(snapshots)-1].Entries) != 1 {
				t.Fatalf("collector ignored saved switch %v: %+v", enabled, got)
			}
			publisher = &RewardPublisher{Mode: "apply", PolicyHome: home}
		}
	}
	r, err := Query(dir, Filter{}, w.At)
	if err != nil || len(r.BandwidthRewards) != 1 {
		t.Fatalf("switch changed observations: %v %+v", err, r)
	}
}

func TestRewardSwitchWaitsForInFlightPublication(t *testing.T) {
	home, dir := t.TempDir(), t.TempDir()
	controller, client, config := newPolicyController(t, home, false)
	appendTraffic(t, dir)
	entered, release := make(chan struct{}), make(chan struct{})
	var first sync.Once
	controller.beforeRead = func() { first.Do(func() { close(entered); <-release }) }
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	pubDone := make(chan PublishStatus, 1)
	go func() {
		pubDone <- (&RewardPublisher{Mode: "apply", PolicyHome: home}).Publish(context.Background(), client, dir, time.Now())
	}()
	<-entered
	setDone := make(chan RewardPolicyStatus, 1)
	setError := make(chan error, 1)
	go func() {
		off := false
		got, err := ExternalRewardPolicy(context.Background(), home, config, &off)
		setError <- err
		setDone <- got
	}()
	select {
	case <-setDone:
		t.Fatal("setting raced the in-flight publisher")
	case <-time.After(25 * time.Millisecond):
	}
	close(release)
	if got := <-pubDone; got.State != "published" {
		t.Fatal(got)
	}
	got := <-setDone
	status, _, _ := controller.view()
	if err := <-setError; err != nil || got.Applied == nil || *got.Applied || got.Configured || status.Mode != "observe" {
		t.Fatalf("completed switch was overwritten: %+v %v", got, err)
	}
}

func TestRewardPolicyRejectsUnacknowledgedSnapshot(t *testing.T) {
	home := t.TempDir()
	controller, _, config := newPolicyController(t, home, false)
	controller.wrongAck = true
	on := true
	got, err := ExternalRewardPolicy(context.Background(), home, config, &on)
	if err != nil || !got.Configured || got.Applied != nil || got.Runtime != "controller_error" {
		t.Fatalf("unacknowledged write claimed success: %+v %v", got, err)
	}
}

func TestDisabledPolicyAcknowledgesRelativeSnapshot(t *testing.T) {
	response := mihomoapi.Response{JSON: map[string]any{"schema_version": 1, "model": smartexternal.RelativeModel, "mode": "apply", "applied": false, "snapshot_mode": "apply", "revision": 2, "runtime_id": "r", "configuration_id": "c", "core_version": "v"}}
	if s, err := decodeRewardStatus(response); err != nil || rewardRuntimeApplied(s) || s.Revision != 2 {
		t.Fatalf("readback: %+v %v", s, err)
	}
}
