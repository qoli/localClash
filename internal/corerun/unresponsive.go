package corerun

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"syscall"
	"time"

	"localclash/internal/runtimesupervision"

	"gopkg.in/yaml.v3"
)

// FailureWindow belongs to one watchdog loop. Never carry samples across
// restarts, healthy checks, generation changes or long scheduling gaps.
type FailureWindow struct {
	pid         int
	hash        string
	start, last time.Time
	samples     int
}

func (w *FailureWindow) persistent(s runtimesupervision.State, at time.Time) bool {
	if w.pid != s.PID || w.hash != s.ConfigSHA256 || s.LastNotice != "runtime_unhealthy" || at.Before(w.last) || at.Sub(w.last) > 15*time.Second {
		*w = FailureWindow{pid: s.PID, hash: s.ConfigSHA256, start: at}
	}
	w.last = at
	w.samples++
	grace := 30 * time.Second
	if s.LastHealthyAt == "" {
		grace = time.Minute
	}
	return w.samples >= 4 && at.Sub(w.start) >= grace
}

// Send only a SOCKS greeting. Even a method rejection proves responsiveness.
// No DNS lookup, WAN connection, proxy credentials or CONNECT request.
func proxyStalled(ctx context.Context, path string) bool {
	data, err := os.ReadFile(path)
	var cfg struct {
		Port    int      `yaml:"mixed-port"`
		Bind    string   `yaml:"bind-address"`
		Allowed []string `yaml:"lan-allowed-ips"`
		Denied  []string `yaml:"lan-disallowed-ips"`
	}
	if err != nil || yaml.Unmarshal(data, &cfg) != nil || cfg.Port < 1 || cfg.Port > 65535 || len(cfg.Allowed)+len(cfg.Denied) > 0 {
		return false
	}
	switch cfg.Bind {
	case "", "*", "0.0.0.0", "127.0.0.1":
	default:
		return false
	}
	probe, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(probe, "tcp", fmt.Sprintf("127.0.0.1:%d", cfg.Port))
	if err != nil {
		return ctx.Err() == nil && (errors.Is(err, context.DeadlineExceeded) || errors.Is(err, syscall.ECONNREFUSED))
	}
	defer conn.Close()
	deadline, _ := probe.Deadline()
	if conn.SetDeadline(deadline) != nil {
		return false
	}
	if _, err = conn.Write([]byte{5, 1, 0}); err != nil {
		return false
	}
	var reply [2]byte
	_, err = io.ReadFull(conn, reply[:])
	return ctx.Err() == nil && errors.Is(err, os.ErrDeadlineExceeded)
}

func stopStalled(ctx context.Context, opts SupervisionCheckOptions, s runtimesupervision.State, now time.Time) error {
	if probeRuntimeHealth(ctx, s.ConfigPath, s.PID, opts.ProbeTimeout, false) == nil || !proxyStalled(ctx, s.ConfigPath) {
		return errors.New("local unresponsiveness no longer confirmed")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := verifyHotReloadSupervisionInputs(&s); err != nil {
		return err
	}
	procs := ManagedRuntimeProcesses()
	if len(procs) != 1 || procs[0].PID != s.PID {
		return errors.New("managed process changed")
	}
	// Keep the same process handle for both signals, including on pidfd kernels.
	process, err := os.FindProcess(s.PID)
	if err != nil {
		return err
	}
	defer process.Release()
	if err := ValidateManagedRuntimeProcess(s.PID, s.CorePath, s.ConfigPath, s.WorkDir, s.LauncherPath); err != nil {
		return err
	}
	appendRuntimeSupervisionEvent(opts.WorkDir, now, map[string]any{"event": "runtime_unresponsive", "pid": s.PID, "snapshot": runtimeSnapshot(s.PID)})
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := process.Signal(syscall.SIGTERM); err != nil {
		return err
	}
	pids := []int{s.PID}
	if !waitForAllExit(pids, 5*time.Second) {
		if err := ValidateManagedRuntimeProcess(s.PID, s.CorePath, s.ConfigPath, s.WorkDir, s.LauncherPath); err != nil {
			return err
		}
		if err := process.Kill(); err != nil {
			return err
		}
		if !waitForAllExit(pids, 5*time.Second) {
			return errors.New("managed process did not exit")
		}
	}
	if len(ManagedRuntimeProcesses()) != 0 {
		return errors.New("managed process still present")
	}
	return nil
}

func runtimeSnapshot(pid int) map[string]string {
	out := map[string]string{}
	if pid > 0 {
		if files, err := os.ReadDir(fmt.Sprintf("/proc/%d/fd", pid)); err == nil {
			out["fd_count"] = fmt.Sprint(len(files))
		}
	}
	if b, err := os.ReadFile("/proc/vmstat"); err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			if n, ok := strings.CutPrefix(line, "oom_kill "); ok {
				out["oom_kill_total"] = n
			}
		}
	}
	for _, path := range []string{"/proc/meminfo", "/proc/loadavg", fmt.Sprintf("/proc/%d/status", pid), "/proc/uptime"} {
		b, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(b), "\n") {
			k, v, ok := strings.Cut(line, ":")
			if !ok && line != "" && (path == "/proc/loadavg" || path == "/proc/uptime") {
				out[path] = line
			}
			switch k {
			case "MemAvailable", "SwapFree", "Threads", "VmRSS", "State", "VmPeak":
				out[k] = strings.TrimSpace(v)
			}
		}
	}
	return out
}
