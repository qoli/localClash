package main

import (
	"context"
	"errors"
	"fmt"

	"localclash/internal/appinit"
	"localclash/internal/corerun"
	"localclash/internal/materialtxn"
	"localclash/internal/mihomotest"
)

type configChange struct {
	targets     []string
	install     func() error
	afterTest   func() error
	afterReload func() error
}

// The caller holds the workspace lock. A failed test or controller readback
// must restore both the saved settings and the previous running configuration.
func applyValidatedConfig(ctx context.Context, state appinit.RuntimeState, previousHash string, change configChange) (bool, error) {
	paths := state.Paths
	running := corerun.Status(runtimeStatusOptions(state)).Running
	if running && previousHash == "" {
		return false, errors.New("the running Mihomo configuration is missing")
	}
	attestation := mihomotest.DefaultAttestationPath(paths.MihomoRuntimeDir)
	cache := mihomotest.DefaultCachePath(paths.MihomoRuntimeDir)
	validation := mihomotest.ValidationOptions{
		CorePath:   paths.CorePath,
		ConfigPath: paths.GeneratedConfig,
		WorkDir:    paths.MihomoRuntimeDir,
		CachePath:  cache,
	}
	reloadOpts := runtimeRestartOptions(state)
	reloadOpts.Strategy = corerun.RestartStrategyHotReload
	var attemptedReload bool
	err := materialtxn.Run(append(change.targets, paths.GeneratedConfig, attestation, cache), func() error {
		if err := change.install(); err != nil {
			return err
		}
		test, err := mihomotest.Test(ctx, mihomotest.TestOptions{
			ValidationOptions: validation,
			Record:            true,
			AttestationPath:   attestation,
		})
		if err != nil {
			return err
		}
		if !test.Passed {
			return errors.New("configuration did not pass Mihomo validation")
		}
		if change.afterTest != nil {
			if err := change.afterTest(); err != nil {
				return err
			}
		}
		if !running {
			return nil
		}
		reloadOpts.ConfigSHA256 = test.ConfigSHA256
		result, err := corerun.Restart(ctx, reloadOpts)
		attemptedReload = result.HotReload != nil
		if err == nil && !result.Reloaded {
			err = fmt.Errorf("configuration reload failed: %s", result.Error)
		} else if err == nil && result.Error != "" {
			err = errors.New(result.Error)
		}
		if err == nil && change.afterReload != nil {
			return change.afterReload()
		}
		return err
	})
	if err != nil && attemptedReload {
		if _, hashErr := mihomotest.VerifyConfigHash(paths.GeneratedConfig, previousHash); hashErr != nil {
			return false, errors.Join(err, hashErr)
		}
		reloadOpts.ConfigSHA256 = previousHash
		rollbackCtx := context.WithoutCancel(ctx)
		if _, validationErr := mihomotest.ValidateCached(rollbackCtx, validation); validationErr != nil {
			return false, errors.Join(err, validationErr)
		}
		restored, rollbackErr := corerun.Restart(rollbackCtx, reloadOpts)
		if rollbackErr == nil && (!restored.Reloaded || restored.Error != "") {
			rollbackErr = fmt.Errorf("restore previous Mihomo configuration: %s", restored.Error)
		}
		err = errors.Join(err, rollbackErr)
	}
	return running && err == nil, err
}
