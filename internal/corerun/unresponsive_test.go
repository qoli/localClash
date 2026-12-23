package corerun

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"localclash/internal/runtimesupervision"
)

func TestFailureWindow(t *testing.T) {
	for _, tc := range []struct {
		name    string
		healthy string
		grace   time.Duration
	}{
		{"established", "previously healthy", 30 * time.Second},
		{"starting", "", time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var w FailureWindow
			s := runtimesupervision.State{PID: 23, LastHealthyAt: tc.healthy, ConfigSHA256: "v1", LastNotice: "runtime_unhealthy"}
			now := time.Now()
			for d := time.Duration(0); d <= tc.grace; d += 5 * time.Second {
				if got := w.persistent(s, now.Add(d)); got != (d == tc.grace) {
					t.Fatalf("at %s persistent=%v", d, got)
				}
			}
			for _, kind := range []string{"pid", "config", "healthy", "gap"} {
				copy := w
				next := s
				tick := now.Add(tc.grace + 5*time.Second)
				switch kind {
				case "pid":
					next.PID++
				case "config":
					next.ConfigSHA256 = "v2"
				case "healthy":
					next.LastNotice = ""
				case "gap":
					tick = tick.Add(time.Minute)
				}
				if copy.persistent(next, tick) {
					t.Fatalf("retained failure after %s", kind)
				}
			}
		})
	}
}

func TestProxyStalledRequiresIndependentLoopbackFailure(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	p := filepath.Join(t.TempDir(), "config.yaml")
	set := func(extra string) {
		t.Helper()
		if err := os.WriteFile(p, []byte(fmt.Sprintf("mixed-port: %d\n%s", listener.Addr().(*net.TCPAddr).Port, extra)), 0600); err != nil {
			t.Fatal(err)
		}
	}
	set("")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			done <- err
			return
		}
		defer conn.Close()
		conn.SetDeadline(time.Now().Add(2 * time.Second))
		var greeting [3]byte
		if _, err = io.ReadFull(conn, greeting[:]); err == nil && greeting == [3]byte{5, 1, 0} {
			_, err = conn.Write([]byte{5, 255})
		} else if err == nil {
			err = fmt.Errorf("unexpected request %v", greeting)
		}
		done <- err
	}()
	if proxyStalled(ctx, p) {
		t.Fatal("method rejection was treated as a hang")
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !proxyStalled(ctx, p) {
		t.Fatal("unresponsive listener went undetected")
	}
	listener.Close()
	if !proxyStalled(ctx, p) {
		t.Fatal("connection refusal went undetected")
	}
	set("lan-disallowed-ips: [127.0.0.1/32]\n")
	if proxyStalled(ctx, p) {
		t.Fatal("restricted listener triggered recovery")
	}
	set("")
	cancel()
	if proxyStalled(ctx, p) {
		t.Fatal("shutdown triggered recovery")
	}
}

func TestWatchdogRecoversOnlyAfterBothProbesFail(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	fixture := newSupervisedFixtureWithConfig(t, fmt.Sprintf("mixed-port: %d\n", ln.Addr().(*net.TCPAddr).Port))
	overrideRuntimeHealth(t, func(_ context.Context, _ string, pid int, _ time.Duration, _ bool) error {
		if pid == fixture.pid {
			return context.DeadlineExceeded
		}
		return nil
	})
	var window FailureWindow
	tick := time.Now()
	opts := SupervisionCheckOptions{WorkDir: fixture.workDir, Failures: &window, Now: func() time.Time { return tick }}
	for i := 0; i <= 6; i++ {
		result, err := CheckSupervision(context.Background(), opts)
		if err != nil {
			t.Fatal(err)
		}
		if i < 6 {
			if result.Action != "observed" || !processRunning(fixture.pid) {
				t.Fatalf("premature stop at %d: %+v", i, result)
			}
		} else {
			if result.PID != fixture.pid {
				defer fixture.crash(result.PID)
			}
			if result.Action != "recovered" || result.PID == fixture.pid || result.Attempt != 1 {
				t.Fatalf("recovery: %+v", result)
			}
		}
		tick = tick.Add(5 * time.Second)
	}
}
