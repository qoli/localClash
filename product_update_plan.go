package main

import (
	"context"
	"path/filepath"
	"runtime"
	"time"

	"localclash/internal/appinit"
	"localclash/internal/coredownload"
	"localclash/internal/dashboard"
	"localclash/internal/runtimeprofile"
	"localclash/internal/updatehttp"
)

type componentPlan struct {
	Current string `json:"current_version,omitempty"`
	Latest  string `json:"latest_version,omitempty"`
	Action  string `json:"action"`
}

func plannedComponent(current, latest string, verified bool) componentPlan {
	action := "verify"
	if verified {
		action = "skip"
	}
	return componentPlan{current, latest, action}
}

// The preview is advisory. Installation always resolves and verifies the
// selected release again, including after a LuCI helper handoff.
func runComponentPlan(state appinit.RuntimeState) error {
	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
	defer cancel()
	if routed, closeIdle, err := updatehttp.Prefer(ctx, state.Paths.GeneratedConfig); err == nil {
		ctx = routed
		defer closeIdle()
	}
	dash := make(chan componentPlan, 1)
	go func() {
		result, err := dashboard.Download(ctx, dashboard.Options{DryRun: true, OutputDir: filepath.Join(state.Paths.MihomoRuntimeDir, "ui", "zashboard")})
		if err != nil {
			dash <- componentPlan{Action: "unknown"}
			return
		}
		dash <- plannedComponent(result.InstalledVersion, result.Version, result.Current)
	}()
	core := componentPlan{Current: state.Core.Version, Action: "unknown"}
	flavor, err := coredownload.FlavorForPath(state.Paths.CorePath)
	profile, profileErr := runtimeprofile.StatusFor(state.Paths.RuntimeProfilePath)
	if err == nil && profileErr == nil {
		results, err := coredownload.Download(ctx, coredownload.Options{DryRun: true, Version: "latest", Flavor: flavor, Target: coredownload.TargetForMode(profile.Mode), TargetOS: runtime.GOOS, TargetArch: runtime.GOARCH, InstalledPath: normalizeCorePathForState(state, state.Paths.CorePath)})
		if err == nil && len(results) == 1 {
			core = plannedComponent(state.Core.Version, results[0].Version, results[0].Current)
		}
	}
	return printProductOK(productEnvelope{OK: true, Summary: "Component update plan resolved.", Status: map[string]any{"mihomo": core, "dashboard": <-dash}})
}
