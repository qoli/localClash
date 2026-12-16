package smartobserve

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"localclash/internal/mihomoapi"
	"localclash/internal/runtimesupervision"
	"localclash/internal/smartexternal"
)

const rewardPolicyFile = "smart-external-rewards-applied.json"

type RewardPolicyStatus struct {
	Configured       bool   `json:"configured"`
	Applied          *bool  `json:"applied"`
	SnapshotRevision uint64 `json:"snapshot_revision"`
	Runtime          string `json:"runtime"`
}

// LocalClash owns the durable setting and applies it through the existing
// snapshot endpoint. Reading the setting never changes the running core.
func ExternalRewardPolicy(ctx context.Context, home, config string, requested *bool) (RewardPolicyStatus, error) {
	var status RewardPolicyStatus
	err := withRewardPolicyLock(home, func() error {
		var err error
		status, err = externalRewardPolicy(ctx, home, config, requested)
		return err
	})
	return status, err
}

// The UI command and background publisher are separate processes. Serialize
// their preference reads and snapshot writes so an in-flight publication cannot
// overwrite a completed switch operation with the previous mode.
func withRewardPolicyLock(home string, fn func() error) error {
	if err := os.MkdirAll(home, 0700); err != nil {
		return err
	}
	return runtimesupervision.WithLock(filepath.Join(home, "external-reward-control"), fn)
}

func readRewardPolicy(home string) (enabled, saved bool, err error) {
	data, err := os.ReadFile(filepath.Join(home, rewardPolicyFile))
	if errors.Is(err, os.ErrNotExist) {
		return true, false, nil
	}
	if err != nil {
		return false, false, err
	}
	switch strings.TrimSpace(string(data)) {
	case "true":
		return true, true, nil
	case "false":
		return false, true, nil
	default:
		return false, true, errors.New("invalid Smart external reward policy")
	}
}

func externalRewardPolicy(ctx context.Context, home, config string, requested *bool) (RewardPolicyStatus, error) {
	var status RewardPolicyStatus
	path := filepath.Join(home, rewardPolicyFile)
	if requested != nil {
		if err := os.MkdirAll(home, 0700); err != nil {
			return status, err
		}
		if err := writeStorageJSON(path, *requested); err != nil {
			return status, err
		}
	}
	configured, _, err := readRewardPolicy(home)
	if err != nil {
		return status, err
	}
	status.Configured = configured
	if requested != nil && status.Configured != *requested {
		return status, errors.New("Smart external reward policy changed during update")
	}
	status.Runtime = "unavailable"
	client, err := mihomoapi.NewFromConfig(config)
	if err != nil {
		return status, nil
	}
	reply, err := client.Request(ctx, mihomoapi.RequestOptions{Method: http.MethodGet, Path: smartexternal.Path, Query: map[string]any{"summary": true}})
	if err != nil {
		switch reply.StatusCode {
		case http.StatusNotFound, http.StatusMethodNotAllowed:
			status.Runtime = "unsupported"
		case 0:
		default:
			status.Runtime = "controller_error"
		}
		return status, nil
	}
	controller, err := decodeRewardStatus(reply)
	if err != nil {
		status.Runtime = "controller_error"
		return status, nil
	}
	setRewardRuntime(&status, controller)
	if configured && !slices.Contains(controller.SupportedModels, smartexternal.RelativeModel) {
		status.Runtime = "unsupported"
		return status, nil
	}
	if requested == nil {
		return status, nil
	}
	if err := syncLegacyRewardPolicy(ctx, client, &controller, configured); err != nil {
		status.Runtime = "controller_error"
		status.Applied = nil
		return status, nil
	}
	wantMode := "observe"
	if configured {
		wantMode = "apply"
	}
	if controller.Mode == wantMode && rewardRuntimeApplied(controller) == configured && controller.Revision != 0 {
		setRewardRuntime(&status, controller)
		return status, nil
	}
	// A mode change does not need a database scan or fabricated bandwidth proof.
	// The next collector publication supplies the current evidence in this mode.
	snapshot := smartexternal.Snapshot{EndpointMode: controller.SupportsEndpointID, SchemaVersion: 1, Model: smartexternal.Model, Mode: "observe", Identity: controller.Identity, BaseRevision: controller.Revision, Revision: controller.Revision + 1, AsOf: time.Now(), Entries: []smartexternal.Entry{}}
	if configured {
		snapshot.Model, snapshot.Mode = smartexternal.RelativeModel, "apply"
	}
	snapshot.RequestPolicy = requestPolicyForSnapshot(snapshot.Mode, controller)
	reply, err = client.Request(ctx, mihomoapi.RequestOptions{Method: http.MethodPut, Path: smartexternal.Path, Body: snapshot})
	if err != nil {
		status.Runtime = "controller_error"
		status.Applied = nil
		return status, nil
	}
	ack, err := acknowledgeRewardSnapshot(reply, snapshot)
	if err != nil {
		status.Runtime = "controller_error"
		status.Applied = nil
		return status, nil
	}
	setRewardRuntime(&status, ack)
	return status, nil
}

func rewardRuntimeApplied(controller smartexternal.Status) bool {
	return controller.Applied && controller.Mode == "apply" && controller.SnapshotMode != "none"
}

func setRewardRuntime(status *RewardPolicyStatus, controller smartexternal.Status) {
	applied := rewardRuntimeApplied(controller)
	status.Applied = &applied
	status.SnapshotRevision = controller.Revision
	status.Runtime = "ready"
}

// One published Smart version added a second gate. Reconcile it only when the
// existing endpoint explicitly reports that extension. Original Smart versions
// need only GET/PUT /smart/external-rewards; no policy endpoint is probed.
func syncLegacyRewardPolicy(ctx context.Context, client *mihomoapi.Client, controller *smartexternal.Status, configured bool) error {
	if controller.SnapshotMode == "" || controller.Applied == configured {
		return nil
	}
	reply, err := client.Request(ctx, mihomoapi.RequestOptions{Method: http.MethodPost, Path: smartexternal.Path + "/policy/reload"})
	if err != nil {
		return err
	}
	obj, _ := reply.JSON.(map[string]any)
	applied, ok := obj["applied"].(bool)
	if !ok || applied != configured || reply.Truncated {
		return fmt.Errorf("legacy Smart reward switch did not acknowledge the saved setting")
	}
	controller.Applied = applied
	return nil
}
