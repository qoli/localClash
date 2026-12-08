package smartobserve

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"localclash/internal/mihomoapi"
	"localclash/internal/smartexternal"
)

func TestExternalRewardPublisherReadbackAndControllerReplacement(t *testing.T) {
	dir := t.TempDir()
	w := trafficWindow(t, 1, 0, 20_000_000)
	appendTraffic(t, dir, scopedRewardPart(t, 1, 0, 1, "192.0.2.10", "www.figma.com", "tcp", "config", w))
	engineResult, err := new(AdviceEngine).Update(dir, w.At)
	if err != nil {
		t.Fatal(err)
	}
	identity := engineResult.Rows[0].Identity
	var revision uint64
	var received smartexternal.Snapshot
	wrongAck := false
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		if req.Header.Get("Authorization") != "Bearer test-secret" {
			t.Error("missing controller authentication")
		}
		if req.URL.Path != smartexternal.Path {
			t.Errorf("unexpected request %s", req.URL.Path)
		}
		if req.Method == http.MethodPut {
			if err := json.NewDecoder(req.Body).Decode(&received); err != nil {
				t.Error(err)
			}
			if received.Mode != "observe" || received.BaseRevision != revision || received.Revision != revision+1 {
				t.Errorf("invalid snapshot: %+v", received)
			}
			revision = received.Revision
		}
		ack := revision
		if wrongAck && req.Method == http.MethodPut {
			ack--
		}
		_ = json.NewEncoder(out).Encode(smartexternal.Status{SchemaVersion: 1, Model: smartexternal.Model, Mode: "observe", Identity: identity, Revision: ack})
	}))
	defer server.Close()
	client, _ := mihomoapi.New(server.URL, "test-secret")
	publisher := new(RewardPublisher)
	status := publisher.Publish(context.Background(), client, dir, w.At)
	if status.State != "published" || status.Applied || status.Entries != 1 || status.Revision != 1 || len(received.Entries) != 1 || received.Entries[0].Points != 20 {
		t.Fatalf("publication: %+v / %+v", status, received)
	}
	status = publisher.Publish(context.Background(), client, dir, w.At.Add(2*time.Minute))
	if status.State != "published" || status.LoadedBatches != 0 || received.Entries[0].Points != 10 {
		t.Fatalf("idle decay publication: %+v / %+v", status, received)
	}
	identity.ConfigurationID = "replacement"
	status = publisher.Publish(context.Background(), client, dir, w.At.Add(3*time.Minute))
	if status.State != "published" || status.Entries != 0 {
		t.Fatalf("old scope transferred to new runtime: %+v", status)
	}
	wrongAck = true
	status = publisher.Publish(context.Background(), client, dir, w.At.Add(4*time.Minute))
	if status.State == "published" || status.Error == "" {
		t.Fatal("wrong revision reported success")
	}
}
func TestExternalRewardPublisherUnsupportedDoesNotChangeObservations(t *testing.T) {
	dir := t.TempDir()
	w := trafficWindow(t, 1, 0, 20_000_000)
	appendTraffic(t, dir, scopedRewardPart(t, 1, 0, 1, "192.0.2.10", "www.figma.com", "tcp", "config", w))
	var writes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodGet {
			writes.Add(1)
		}
		out.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()
	client, _ := mihomoapi.New(server.URL, "")
	result := new(RewardPublisher).Publish(context.Background(), client, dir, w.At)
	if result.State != "unsupported" || result.Applied || writes.Load() != 0 {
		t.Fatalf("unsupported controller: %+v", result)
	}
	r, err := Query(dir, Filter{}, w.At)
	if err != nil || len(r.BandwidthRewards) != 1 {
		t.Fatalf("controller failure affected retained data: %v %+v", err, r)
	}
}
func TestExternalRewardStatusValidationAndNoSecretErrors(t *testing.T) {
	for _, body := range []any{
		map[string]any{"schema_version": 1, "model": smartexternal.Model, "mode": "apply", "runtime_id": "r", "configuration_id": "c", "core_version": "v"},
		map[string]any{"schema_version": 1, "model": smartexternal.Model, "mode": "observe", "runtime_id": "r", "core_version": "v"},
	} {
		_, err := decodeRewardStatus(mihomoapi.Response{JSON: body})
		if err == nil {
			t.Fatal("incompatible status accepted")
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	wake := make(chan struct{}, 1)
	wake <- struct{}{}
	done := make(chan PublishStatus, 1)
	dir := t.TempDir()
	go RunRewardPublisher(ctx, dir, "missing-secret-config", "observe", wake, func(s PublishStatus) { done <- s })
	select {
	case status := <-done:
		if strings.Contains(status.Error, "missing-secret-config") || status.Error == "" {
			t.Fatalf("configuration path leaked or error missing: %+v", status)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("publisher did not report failure")
	}
	cancel()
}

func TestRelativePublisherAppliesOnlyAcknowledgedModel(t *testing.T) {
	dir := t.TempDir()
	w := trafficWindow(t, 1, 0, 200000)
	appendTraffic(t, dir, scopedRewardPart(t, 1, 0, 1, "192.0.2.10", "www.figma.com", "tcp", "config", w))
	controller := smartexternal.Status{SchemaVersion: 1, Model: smartexternal.Model, Mode: "observe", Identity: rewardIdentity()}
	controller.CoreVersion = "test-core"
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodPut {
			var snap smartexternal.Snapshot
			if err := json.NewDecoder(req.Body).Decode(&snap); err != nil {
				t.Error(err)
			}
			if snap.Mode != "apply" || snap.Model != smartexternal.RelativeModel || len(snap.Entries) != 1 || snap.Entries[0].Points != 0 {
				t.Errorf("unexpected active snapshot: %+v", snap)
			}
			controller.Revision, controller.Model, controller.Mode, controller.Applied = snap.Revision, snap.Model, snap.Mode, true
		}
		json.NewEncoder(out).Encode(controller)
	}))
	defer server.Close()
	client, _ := mihomoapi.New(server.URL, "")
	pub := RewardPublisher{Mode: "apply"}
	if got := pub.Publish(context.Background(), client, dir, w.At); got.State != "unsupported" || controller.Revision != 0 {
		t.Fatal(got)
	}
	controller.SupportedModels = []string{smartexternal.RelativeModel}
	if got := pub.Publish(context.Background(), client, dir, w.At); got.State != "published" || !got.Applied || got.Revision != 1 {
		t.Fatal(got)
	}
}
