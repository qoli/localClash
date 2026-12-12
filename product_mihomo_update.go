package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"

	"localclash/internal/appinit"
	"localclash/internal/coredownload"
	"localclash/internal/corerun"
	"localclash/internal/mihomotest"
	"localclash/internal/runtimeprofile"
	"localclash/internal/updateproof"
)

const stagedMihomoEnv = "LOCALCLASH_STAGED_MIHOMO"

type mihomoUpdateStatus struct {
	Downloads          []coredownload.Result        `json:"downloads"`
	Promoted           []string                     `json:"promoted"`
	StagedCore         string                       `json:"staged_core,omitempty"`
	Removed            []string                     `json:"removed,omitempty"`
	Changed            bool                         `json:"changed"`
	ConfigValidation   *mihomotest.ValidationResult `json:"config_validation,omitempty"`
	ValidationRequired bool                         `json:"validation_required"`
}

type mihomoPromotion struct {
	target    string
	backup    string
	hadTarget bool
	backedUp  bool
	promoted  bool
}

func mihomoMaterialCore(corePath string) string {
	if staged := os.Getenv(stagedMihomoEnv); staged != "" {
		return staged
	}
	return corePath
}

func updateMihomoComponents(ctx context.Context, state appinit.RuntimeState, stageDir string) (mihomoUpdateStatus, error) {
	return updateSelectedMihomo(ctx, state, true, "", stageDir)
}

func updateSelectedMihomo(ctx context.Context, state appinit.RuntimeState, validateCurrentConfig bool, requestedMode, stageDir string) (mihomoUpdateStatus, error) {
	status := mihomoUpdateStatus{}
	flavor, err := coredownload.FlavorForPath(state.Paths.CorePath)
	if err != nil {
		return status, err
	}
	target := coredownload.TargetHost
	if state.Paths.RuntimeProfilePath != "" {
		profile, err := runtimeprofile.StatusFor(state.Paths.RuntimeProfilePath)
		if err != nil {
			return status, err
		}
		target = coredownload.TargetForMode(profile.Mode)
	}
	if requestedMode != "" {
		target = coredownload.TargetForMode(requestedMode)
	}
	candidateParent := filepath.Join(productWorkspaceRoot(state), ".runtime")
	if stageDir != "" {
		candidateParent, err = filepath.Abs(stageDir)
		if err != nil {
			return status, fmt.Errorf("resolve Mihomo staging directory: %w", err)
		}
	} else if err := os.MkdirAll(candidateParent, 0o755); err != nil {
		return status, fmt.Errorf("create Mihomo update transaction root: %w", err)
	}
	candidateRoot, err := os.MkdirTemp(candidateParent, ".mihomo-update-")
	if err != nil {
		return status, fmt.Errorf("create Mihomo update transaction: %w", err)
	}
	defer func() {
		if status.StagedCore == "" {
			_ = os.RemoveAll(candidateRoot)
		}
	}()

	installed := normalizeCorePathForState(state, state.Paths.CorePath)
	opts := coredownload.Options{
		Version:    "latest",
		Flavor:     flavor,
		Target:     target,
		TargetOS:   runtime.GOOS,
		TargetArch: runtime.GOARCH,
		OutputDir:  candidateRoot,
		Repo:       "MetaCubeX/mihomo",
		Force:      true,
	}
	if validateCurrentConfig {
		opts.InstalledPath = installed
	}
	if stageDir != "" && state.Paths.RuntimeRoot != "" {
		opts.RetryPath = filepath.Join(state.Paths.RuntimeRoot, "one-click-retry")
	}
	downloads, err := downloadCore(ctx, opts)
	status.Downloads = downloads
	if err != nil {
		return status, err
	}

	if opts.RetryPath != "" {
		_ = os.Remove(opts.RetryPath)
	}
	if len(downloads) == 1 && downloads[0].Current {
		status.Downloads[0].OutputPath = installed
		return status, nil
	}
	candidates, err := checkedMihomoCandidates(downloads, filepath.Base(state.Paths.CorePath))
	if err != nil {
		return status, err
	}
	selectedCandidate, ok := candidates[filepath.Base(state.Paths.CorePath)]
	if !ok {
		return status, fmt.Errorf("Mihomo update candidates do not include selected core %q", filepath.Base(state.Paths.CorePath))
	}

	runtimeStatus := corerun.Status(runtimeStatusOptions(state))
	_, configErr := os.Stat(state.Paths.GeneratedConfig)
	switch {
	case configErr == nil && validateCurrentConfig && !(stageDir != "" && runtimeStatus.CoreSwitchPending):
		status.ValidationRequired = true
		validation, validateErr := mihomotest.ValidateCached(ctx, mihomotest.ValidationOptions{
			CorePath:   selectedCandidate,
			ConfigPath: state.Paths.GeneratedConfig,
			WorkDir:    state.Paths.MihomoRuntimeDir,
			CachePath:  filepath.Join(candidateRoot, "config-validation-cache.json"),
			Force:      true,
		})
		status.ConfigValidation = &validation
		if validateErr != nil {
			return status, fmt.Errorf("validate candidate Mihomo against current generated config: %w", validateErr)
		}
	case configErr == nil:
		// A different flavor must be tested against its newly rendered config,
		// not the old flavor's generated groups. Configuration/start owns that test.
	case os.IsNotExist(configErr) && runtimeStatus.Running:
		return status, fmt.Errorf("current generated config %q is missing while Mihomo runtime is running", state.Paths.GeneratedConfig)
	case os.IsNotExist(configErr):
		// A first installation has no known-good generated config yet. The
		// candidate remains subject to the normal config-test before first start.
	default:
		return status, fmt.Errorf("inspect current generated config %q: %w", state.Paths.GeneratedConfig, configErr)
	}

	targetDir := filepath.Dir(state.Paths.CorePath)
	changed, err := mihomoCandidatesChanged(candidates, targetDir)
	if err != nil {
		return status, err
	}
	status.Changed = changed
	if len(downloads) == 1 && downloads[0].ArchiveSHA != "" {
		// Even if staging fails later this receipt can only match the actual installed bytes.
		r := updateproof.Receipt{Source: downloads[0].ArchiveSHA, Local: updateproof.File(selectedCandidate), Version: downloads[0].Version}
		if err := r.Save(installed + ".release.json"); err != nil {
			fmt.Fprintln(os.Stderr, "component: cannot cache release identity:", err)
		}
	}
	if stageDir != "" && changed {
		// The caller owns the staging directory until restart or task failure.
		status.StagedCore = selectedCandidate
		return status, nil
	}
	if changed {
		promoted, promoteErr := promoteMihomoCandidates(candidates, targetDir)
		status.Promoted = promoted
		if promoteErr != nil {
			return status, promoteErr
		}
	}
	for index := range status.Downloads {
		status.Downloads[index].OutputPath = filepath.Join(targetDir, filepath.Base(status.Downloads[index].OutputPath))
	}
	if stageDir == "" && status.ValidationRequired {
		removed, cleanupErr := corerun.PruneUnusedCores(runtimeStatusOptions(state))
		status.Removed = removed
		status.Changed = status.Changed || len(removed) > 0
		if cleanupErr != nil {
			return status, cleanupErr
		}
	}
	return status, nil
}

func mihomoCandidatesChanged(candidates map[string]string, targetDir string) (bool, error) {
	for name, candidate := range candidates {
		target := filepath.Join(targetDir, name)
		candidateSHA, err := mihomotest.ConfigSHA256(candidate)
		if err != nil {
			return false, fmt.Errorf("hash Mihomo update candidate %q: %w", candidate, err)
		}
		targetSHA, err := mihomotest.ConfigSHA256(target)
		if os.IsNotExist(err) {
			return true, nil
		}
		if err != nil {
			return false, fmt.Errorf("hash managed Mihomo binary %q: %w", target, err)
		}
		if candidateSHA != targetSHA {
			return true, nil
		}
	}
	return false, nil
}

func checkedMihomoCandidates(downloads []coredownload.Result, selected string) (map[string]string, error) {
	want := map[string]bool{selected: true}
	candidates := make(map[string]string, len(want))
	for _, result := range downloads {
		name := filepath.Base(result.OutputPath)
		if !want[name] {
			return nil, fmt.Errorf("unexpected Mihomo update candidate %q", result.OutputPath)
		}
		if _, exists := candidates[name]; exists {
			return nil, fmt.Errorf("duplicate Mihomo update candidate %q", name)
		}
		info, err := os.Stat(result.OutputPath)
		if err != nil {
			return nil, fmt.Errorf("inspect Mihomo update candidate %q: %w", result.OutputPath, err)
		}
		if !info.Mode().IsRegular() || info.Mode()&0o111 == 0 {
			return nil, fmt.Errorf("Mihomo update candidate %q is not an executable regular file", result.OutputPath)
		}
		candidates[name] = result.OutputPath
	}
	for name := range want {
		if _, ok := candidates[name]; !ok {
			return nil, fmt.Errorf("Mihomo update candidate %q is missing", name)
		}
	}
	return candidates, nil
}

func promoteMihomoCandidates(candidates map[string]string, targetDir string) ([]string, error) {
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		return nil, fmt.Errorf("create managed Mihomo directory: %w", err)
	}
	names := make([]string, 0, len(candidates))
	for name := range candidates {
		names = append(names, name)
	}
	sort.Strings(names)
	promotions := make([]mihomoPromotion, 0, len(names))
	rollback := func() error {
		var rollbackErr error
		for index := len(promotions) - 1; index >= 0; index-- {
			entry := promotions[index]
			if entry.promoted {
				if err := os.Remove(entry.target); err != nil && !os.IsNotExist(err) && rollbackErr == nil {
					rollbackErr = err
				}
			}
			if entry.backedUp {
				if err := os.Rename(entry.backup, entry.target); err != nil && rollbackErr == nil {
					rollbackErr = err
				}
			}
		}
		return rollbackErr
	}

	for _, name := range names {
		target := filepath.Join(targetDir, name)
		entry := mihomoPromotion{target: target, backup: target + ".previous"}
		if _, err := os.Lstat(entry.backup); err == nil {
			return nil, fmt.Errorf("stale Mihomo rollback artifact exists: %s", entry.backup)
		} else if !os.IsNotExist(err) {
			return nil, fmt.Errorf("inspect Mihomo rollback artifact %q: %w", entry.backup, err)
		}
		if _, err := os.Lstat(target); err == nil {
			entry.hadTarget = true
		} else if !os.IsNotExist(err) {
			return nil, fmt.Errorf("inspect managed Mihomo binary %q: %w", target, err)
		}
		promotions = append(promotions, entry)
	}
	for index := range promotions {
		entry := &promotions[index]
		if !entry.hadTarget {
			continue
		}
		if err := os.Rename(entry.target, entry.backup); err != nil {
			if rollbackErr := rollback(); rollbackErr != nil {
				return nil, fmt.Errorf("prepare Mihomo rollback for %q: %v; rollback failed: %w", entry.target, err, rollbackErr)
			}
			return nil, fmt.Errorf("prepare Mihomo rollback for %q: %w", entry.target, err)
		}
		entry.backedUp = true
	}

	for index, name := range names {
		if err := os.Rename(candidates[name], promotions[index].target); err != nil {
			if rollbackErr := rollback(); rollbackErr != nil {
				return nil, fmt.Errorf("promote Mihomo candidate %q: %v; rollback failed: %w", name, err, rollbackErr)
			}
			return nil, fmt.Errorf("promote Mihomo candidate %q: %w", name, err)
		}
		promotions[index].promoted = true
	}

	promoted := make([]string, 0, len(promotions))
	for _, entry := range promotions {
		promoted = append(promoted, entry.target)
		if entry.hadTarget {
			if err := os.Remove(entry.backup); err != nil {
				return promoted, fmt.Errorf("remove committed Mihomo rollback artifact %q: %w", entry.backup, err)
			}
		}
	}
	return promoted, nil
}
