package corerun

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestCoreSelectionPreservesRunningIdentityUntilProcessRestart(t *testing.T) {
	for _, names := range [][2]string{{"lc-mihomo-meta", "lc-mihomo-smart"}, {"lc-mihomo-smart", "lc-mihomo-meta"}} {
		t.Run(names[0]+"_to_"+names[1], func(t *testing.T) {
			dir := t.TempDir()
			oldCore, selected := filepath.Join(dir, names[0]), filepath.Join(dir, names[1])
			for _, core := range []string{oldCore, selected} {
				writeStartExecutable(t, core, "#!/bin/sh\nif [ \"$1\" = \"-v\" ]; then echo Mihomo-test; exit 0; fi\nfor arg in \"$@\"; do if [ \"$arg\" = \"-t\" ]; then exit 0; fi; done\nexec sleep 30\n")
			}
			config := writeStartConfig(t, dir)
			workDir := filepath.Join(dir, "runtime")
			if err := os.MkdirAll(workDir, 0o755); err != nil {
				t.Fatal(err)
			}
			table := stubProcessTable(t)
			current := exec.Command("sleep", "30")
			if err := current.Start(); err != nil {
				t.Fatal(err)
			}
			defer killProcess(current.Process.Pid)
			go func() { _ = current.Wait(); table.remove(current.Process.Pid) }()
			table.add(current.Process.Pid, names[0], []string{oldCore, "-d", workDir, "-f", config})
			status := Status(StatusOptions{CorePath: selected, ConfigPath: config, WorkDir: workDir})
			if !status.Running || status.PID != current.Process.Pid || !status.CoreSwitchPending || status.RunningCore != managedCoreFlavor(oldCore) || status.SelectedCore != managedCoreFlavor(selected) {
				t.Fatalf("pending selection hid active runtime: %+v", status)
			}
			// A switch is inapplicable to hot reload even before an attestation
			// exists. Do not send the caller down the config-test/reload path.
			reload, err := Restart(context.Background(), RestartOptions{CorePath: selected, ConfigPath: config, WorkDir: workDir, Strategy: RestartStrategyHotReload})
			if err != nil || reload.Reloaded || !strings.Contains(reload.Error, "requires strategy=process_restart") || !processRunning(current.Process.Pid) {
				t.Fatalf("hot reload must reject pending selection without stopping it: %+v, %v", reload, err)
			}
			stubAfterProcessStart(t, func(cmd *exec.Cmd) {
				table.add(cmd.Process.Pid, names[1], []string{selected, "-d", workDir, "-f", config})
				t.Cleanup(func() { killProcess(cmd.Process.Pid) })
			})
			restart, err := Restart(context.Background(), RestartOptions{CorePath: selected, ConfigPath: config, WorkDir: workDir, Strategy: RestartStrategyProcess})
			if err != nil || restart.Error != "" || !restart.Restarted || !restart.Status.Running || restart.Status.CoreSwitchPending || restart.Status.RunningCore != managedCoreFlavor(selected) || restart.Status.PID == current.Process.Pid {
				t.Fatalf("explicit restart did not activate selection: %+v, %v", restart, err)
			}
		})
	}
}
