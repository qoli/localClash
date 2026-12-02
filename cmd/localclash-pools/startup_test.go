package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"localclash/internal/capability"
	"localclash/internal/poolcontract"

	"gopkg.in/yaml.v3"
)

func TestStartupCatchUpRequiresCurrentMeasuredBulk(t *testing.T) {
	workDir := t.TempDir()
	pool, _ := poolcontract.Lookup(poolcontract.BulkCapability)
	input, err := poolcontract.NewInput([]map[string]any{{"name": "exit", "type": "http"}})
	if err != nil {
		t.Fatal(err)
	}
	config := map[string]any{"proxies": input.Proxies, poolcontract.RevisionKey: input.Revision,
		"proxy-providers": map[string]any{pool.Provider: map[string]any{"type": "file", "path": pool.Path(input.Revision)}}}
	data, err := yaml.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workDir, "config.yaml"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(workDir, pool.Path(input.Revision))
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	bootstrap, _, err := poolcontract.ResultProviderData(pool, input, poolcontract.BulkSeed([]string{"exit"}))
	if err != nil {
		t.Fatal(err)
	}
	measured, _, err := poolcontract.ResultProviderData(pool, input, capability.Result{Phase: capability.PhaseQualification,
		Qualified: []string{"exit"}, BulkTiers: map[string]string{"exit": "HD"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name        string
		provider    []byte
		wantPending bool
	}{
		{"missing", nil, true},
		{"published v0.139 bootstrap", []byte(`{"x-localclash-qualification-version":4,"proxies":[{"name":"YT/reserve exit","type":"http"}]}`), true},
		{"unmeasured current", bootstrap, true},
		{"measured current", measured, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.provider != nil {
				if err := poolcontract.WriteFile(path, tc.provider); err != nil {
					t.Fatal(err)
				}
			}
			pending, err := startupPendingPools(workDir, true)
			if err != nil || slices.Contains(pending, pool.Capability) != tc.wantPending {
				t.Fatalf("startup pending=%v error=%v; want bulk=%t", pending, err, tc.wantPending)
			}
			if pending, err := startupPendingPools(workDir, false); err != nil || len(pending) != 0 {
				t.Fatalf("disabled enhancement scheduled bulk: %v, %v", pending, err)
			}
		})
	}

	// Before any network operation, the real scheduler must show the catch-up
	// as immediately due and stop presenting the previous version's ten members.
	if err := poolcontract.WriteFile(path, bootstrap); err != nil {
		t.Fatal(err)
	}
	statusPath := filepath.Join(workDir, poolcontract.Directory, "schedule.json")
	if err := os.WriteFile(statusPath, []byte(fmt.Sprintf(`{"youtube_qualification_version":%d,"youtube_bulk":{"measured":10},"qualified":{"%s":10,"%s":50}}`, pool.QualificationVersion, pool.Capability, poolcontract.AutoCapability)), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	started := time.Now()
	if err := schedule(ctx, workDir, "30m", true); !errors.Is(err, context.Canceled) {
		t.Fatalf("schedule error=%v", err)
	}
	data, err = os.ReadFile(statusPath)
	if err != nil {
		t.Fatal(err)
	}
	var status scheduleStatus
	if err := json.Unmarshal(data, &status); err != nil {
		t.Fatal(err)
	}
	_, hasStaleBulk := status.Qualified[pool.Capability]
	if status.NextRunAt == nil || status.NextRunAt.Before(started) || status.NextRunAt.After(time.Now()) || !slices.Equal(status.Pending, []string{pool.Capability}) || status.BulkQuality != nil || hasStaleBulk || status.Qualified[poolcontract.AutoCapability] != 50 {
		t.Fatalf("startup delayed qualification or retained stale bulk state: %+v", status)
	}
	if err := poolcontract.WriteFile(path, measured); err != nil {
		t.Fatal(err)
	}
	for _, version := range []int{4, pool.QualificationVersion} {
		if err := os.WriteFile(statusPath, []byte(fmt.Sprintf(`{"youtube_qualification_version":%d,"youtube_bulk":{"measured":10},"qualified":{"%s":10}}`, version, pool.Capability)), 0o600); err != nil {
			t.Fatal(err)
		}
		started := time.Now()
		if err := schedule(ctx, workDir, "30m", true); !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		data, err = os.ReadFile(statusPath)
		if err != nil {
			t.Fatal(err)
		}
		status = scheduleStatus{}
		if err := json.Unmarshal(data, &status); err != nil {
			t.Fatal(err)
		}
		if status.NextRunAt == nil || status.NextRunAt.Before(started.Add(30*time.Minute)) || len(status.Pending) > 0 || status.Refreshing {
			t.Fatalf("restart of measured pool scheduled an unnecessary probe: %+v", status)
		}
		if (status.BulkQuality != nil) != (version == pool.QualificationVersion) {
			t.Fatalf("qualification version %d retained the wrong status: %+v", version, status)
		}
	}
}
