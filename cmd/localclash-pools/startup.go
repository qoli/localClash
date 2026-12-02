package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"localclash/internal/poolcontract"
)

// An unmeasured or old bulk provider must not wait a full user-selected period
// before its first qualification. Already measured current providers keep the
// normal schedule; they are not re-probed merely because procd restarted us.
func startupPendingPools(workDir string, enhanced bool) ([]string, error) {
	if !enhanced {
		return nil, nil
	}
	data, err := os.ReadFile(filepath.Join(workDir, "config.yaml"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil // Initialization has not rendered a runtime yet.
	}
	if err != nil {
		return nil, fmt.Errorf("read scheduled pool configuration: %w", err)
	}
	input, pools, err := decodePoolConfig(data)
	if err != nil {
		return nil, err
	}
	for _, pool := range pools {
		if pool.Capability != poolcontract.BulkCapability {
			continue
		}
		ready, err := poolcontract.PreparedProvider(pool, filepath.Join(workDir, pool.Path(input.Revision)))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("inspect initial bulk qualification: %w", err)
		}
		if !ready {
			return []string{pool.Capability}, nil
		}
	}
	return nil, nil
}
