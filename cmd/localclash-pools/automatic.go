package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"localclash/internal/capability"
	"localclash/internal/poolcontract"
	"localclash/internal/poolprepare"
	"localclash/internal/runtimeprofile"
	"localclash/internal/runtimesupervision"
)

const automaticPeriod = time.Minute

type automaticStatus struct {
	CheckedAt time.Time `json:"checked_at"`
	State     string    `json:"state"`
	Eligible  int       `json:"eligible"`
	Selected  int       `json:"selected"`
}

// Service qualification can take several minutes. A separate single-flight
// loop keeps health-based selection current without starting any new probes.
func scheduleAutomatic(ctx context.Context, workDir string) {
	ticker := time.NewTicker(automaticPeriod)
	defer ticker.Stop()
	path := filepath.Join(workDir, poolcontract.Directory, "automatic.json")
	for ctx.Err() == nil {
		status, err := refreshAutomatic(ctx, workDir)
		if ctx.Err() != nil {
			return
		}
		if errors.Is(err, poolprepare.ErrNoHealthHistory) {
			status.State = "waiting"
		} else if err != nil {
			status.State = "error"
			fmt.Fprintln(os.Stderr, "refresh Smart automatic selection:", err)
		}
		if status.State == "inactive" {
			// Old Smart versions have no automatic provider to report.
			if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
				fmt.Fprintln(os.Stderr, "clear Smart automatic status:", err)
			}
		} else {
			status.CheckedAt = time.Now().UTC()
			data, err := json.Marshal(status)
			if err == nil {
				err = poolcontract.WriteFile(path, data)
			}
			if err != nil {
				fmt.Fprintln(os.Stderr, "write Smart automatic status:", err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func refreshAutomatic(ctx context.Context, workDir string) (automaticStatus, error) {
	status := automaticStatus{State: "inactive"}
	state, err := runtimesupervision.Read(workDir)
	if errors.Is(err, os.ErrNotExist) || (err == nil && (state.State != runtimesupervision.StateRunning || filepath.Base(state.CorePath) != runtimeprofile.ManagedSmartCoreName)) {
		return status, nil
	}
	if err != nil {
		return status, err
	}
	live, config, err := readActiveRuntime(workDir)
	if err != nil {
		return status, err
	}
	defer live.client.HTTPClient.CloseIdleConnections()
	input, err := poolcontract.AutomaticInput(config)
	if err != nil || input.Revision == "" {
		return status, err
	}
	pool := poolcontract.Automatic()
	previous, err := live.members(ctx, pool)
	if err != nil {
		return status, err
	}
	selection, err := poolprepare.SelectAutomatic(ctx, input, live.client, previous, time.Time{})
	if err != nil {
		return status, err
	}
	path := filepath.Join(workDir, pool.Path(input.Revision))
	if err := publish(ctx, live, pool, path, input, capability.Result{Qualified: selection.Names}); err != nil {
		return status, err
	}
	status.State = "ready"
	status.Eligible = selection.Eligible
	status.Selected = len(selection.Names)
	return status, nil
}

// Atomic replacement already wakes Mihomo's file watcher. Racing a PUT
// against it can replace adapters twice and corrupt the fetcher's state.
func (live *activeRuntime) awaitAutomatic(ctx context.Context, pool poolcontract.Pool, expected []string) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		got, err := live.members(ctx, pool)
		if err != nil {
			return err
		}
		if slices.Equal(got, expected) {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for Smart automatic provider membership (expected %d, read %d): %w", len(expected), len(got), ctx.Err())
		case <-ticker.C:
		}
	}
}
