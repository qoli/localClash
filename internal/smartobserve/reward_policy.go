package smartobserve

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"localclash/internal/mihomoapi"
	"localclash/internal/smartexternal"
)

const rewardPolicyFile = "smart-external-rewards-applied.json"

type RewardPolicyStatus struct {
	Configured       bool   `json:"configured"`
	Applied          *bool  `json:"applied"`
	SnapshotRevision uint64 `json:"snapshot_revision"`
	Runtime          string `json:"runtime"`
}

// The setting lives in the managed Mihomo home. Mihomo reads it on configuration
// load, including when the collector is stopped or migrating observations.
func ExternalRewardPolicy(ctx context.Context, home, config string, requested *bool) (RewardPolicyStatus, error) {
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
	data, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		status.Configured = true
	case err != nil:
		return status, err
	default:
		switch strings.TrimSpace(string(data)) {
		case "true":
			status.Configured = true
		case "false":
		default:
			return status, errors.New("invalid Smart external reward policy")
		}
	}
	if requested != nil && status.Configured != *requested {
		return status, errors.New("Smart external reward policy changed during update")
	}
	status.Runtime = "unavailable"
	client, err := mihomoapi.NewFromConfig(config)
	if err != nil {
		return status, nil
	}
	policyPath := smartexternal.Path + "/policy"
	method := http.MethodGet
	if requested != nil {
		method = http.MethodPost
		policyPath += "/reload"
	}
	reply, err := client.Request(ctx, mihomoapi.RequestOptions{Method: method, Path: policyPath})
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
	obj, _ := reply.JSON.(map[string]any)
	applied, ok := obj["applied"].(bool)
	revision, valid := obj["snapshot_revision"].(float64)
	if !ok || !valid || revision < 0 || reply.Truncated {
		return status, fmt.Errorf("invalid Smart external reward policy response")
	}
	status.Applied = &applied
	status.SnapshotRevision = uint64(revision)
	status.Runtime = "ready"
	return status, nil
}
