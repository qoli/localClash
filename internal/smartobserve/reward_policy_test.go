package smartobserve

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"localclash/internal/mihomoapi"
	"localclash/internal/smartexternal"
)

func TestRewardPolicyPersistAndControllerReadback(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, "config.yaml")
	read := func(value *bool) RewardPolicyStatus {
		t.Helper()
		status, err := ExternalRewardPolicy(context.Background(), home, path, value)
		if err != nil {
			t.Fatal(err)
		}
		return status
	}
	if p := read(nil); !p.Configured || p.Applied != nil || p.Runtime != "unavailable" {
		t.Fatalf("new workspace: %+v", p)
	}
	off := false
	if p := read(&off); p.Configured || p.Applied != nil {
		t.Fatalf("offline write: %+v", p)
	}
	if read(nil).Configured {
		t.Fatal("lost offline preference")
	}
	handler := http.NewServeMux()
	handler.HandleFunc("/smart/external-rewards/policy/reload", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			t.Errorf("method %s", r.Method)
		}
		raw, err := os.ReadFile(filepath.Join(home, rewardPolicyFile))
		if err != nil || strings.TrimSpace(string(raw)) != "true" {
			t.Errorf("reload before durable write: %q %v", raw, err)
		}
		fmt.Fprint(w, `{"applied":true,"snapshot_revision":0}`)
	})
	server := httptest.NewServer(handler)
	defer server.Close()
	if err := os.WriteFile(path, []byte("external-controller: "+strings.TrimPrefix(server.URL, "http://")+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if p := read(nil); p.Configured || p.Applied != nil || p.Runtime != "unsupported" {
		t.Fatalf("older core: %+v", p)
	}
	on := true
	if p := read(&on); !p.Configured || p.Applied == nil || !*p.Applied || p.SnapshotRevision != 0 {
		t.Fatalf("live write: %+v", p)
	}
}

func TestDisabledPolicyAcknowledgesRelativeSnapshot(t *testing.T) {
	response := mihomoapi.Response{JSON: map[string]any{"schema_version": 1, "model": smartexternal.RelativeModel, "mode": "apply", "applied": false, "snapshot_mode": "apply", "revision": 2, "runtime_id": "r", "configuration_id": "c", "core_version": "v"}}
	if s, err := decodeRewardStatus(response); err != nil || s.Applied || s.Revision != 2 {
		t.Fatalf("readback: %+v %v", s, err)
	}
}
