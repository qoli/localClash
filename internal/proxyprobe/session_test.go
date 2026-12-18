package proxyprobe

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestDialContextUsesCandidateCONNECTAndPreservesBufferedGreeting(t *testing.T) {
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect || r.Host != "smtp.example:587" {
			t.Errorf("proxy request = %s %s", r.Method, r.Host)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		fmt.Fprint(conn, "HTTP/1.1 200 Connection Established\r\n\r\n220 smtp.example ready\r\n")
		data := make([]byte, len("QUIT\r\n"))
		if _, err := io.ReadFull(conn, data); err != nil || string(data) != "QUIT\r\n" {
			t.Errorf("tunnel data = %q, %v", data, err)
		}
		fmt.Fprint(conn, "221 bye\r\n")
	}))
	defer proxy.Close()
	session := &Session{ports: []int{proxy.Listener.Addr().(*net.TCPAddr).Port}}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	conn, err := session.DialContext(ctx, 0, "smtp.example:587")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	data := make([]byte, len("220 smtp.example ready\r\n"))
	if _, err := io.ReadFull(conn, data); err != nil || string(data) != "220 smtp.example ready\r\n" {
		t.Fatalf("greeting after CONNECT = %q, %v", data, err)
	}
	fmt.Fprint(conn, "QUIT\r\n")
	data = make([]byte, len("221 bye\r\n"))
	if _, err := io.ReadFull(conn, data); err != nil || string(data) != "221 bye\r\n" {
		t.Fatalf("SMTP response = %q, %v", data, err)
	}
}

func TestDialContextRejectsFailedOrStalledCONNECT(t *testing.T) {
	for _, status := range []int{http.StatusBadGateway, 0} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			release := make(chan struct{})
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if status == 0 {
					<-release
					return
				}
				w.WriteHeader(status)
			}))
			defer proxy.Close()
			defer close(release)
			session := &Session{ports: []int{proxy.Listener.Addr().(*net.TCPAddr).Port}}
			ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
			defer cancel()
			conn, err := session.DialContext(ctx, 0, "smtp.example:587")
			if err == nil || conn != nil {
				t.Fatalf("CONNECT %d = %v, %v", status, conn, err)
			}
		})
	}
	if _, err := (*Session)(nil).DialContext(t.Context(), 0, "smtp.example:587"); err == nil {
		t.Fatal("nil session accepted a TCP tunnel")
	}
}

func TestHTTPClientReusesConnectionsWhenRequested(t *testing.T) {
	var opened atomic.Int32
	proxy := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Host != "doh.example" {
			t.Errorf("proxy request host = %q, want doh.example", r.URL.Host)
		}
		_, _ = io.WriteString(w, "response")
	}))
	proxy.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			opened.Add(1)
		}
	}
	proxy.Start()
	defer proxy.Close()
	session := &Session{ports: []int{proxy.Listener.Addr().(*net.TCPAddr).Port}}
	for _, test := range []struct {
		reuse bool
		want  int32
	}{
		{true, 1}, {false, 2},
	} {
		opened.Store(0)
		client, err := session.HTTPClient(0, time.Second, test.reuse)
		if err != nil {
			t.Fatal(err)
		}
		for range 2 {
			resp, err := client.Get("http://doh.example/dns-query")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := io.Copy(io.Discard, resp.Body); err != nil {
				t.Error(err)
			}
			_ = resp.Body.Close()
		}
		client.CloseIdleConnections()
		if got := opened.Load(); got != test.want {
			t.Errorf("reuse=%t opened %d connections for two requests, want %d", test.reuse, got, test.want)
		}
	}
}

func TestWriteConfigUsesAllDefinitionsAndDedicatedCandidateListeners(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	proxies := []map[string]any{
		{"name": "US 01", "type": "ss", "server": "127.0.0.1", "port": 10001, "cipher": "aes-128-gcm", "password": "secret"},
		{"name": "US alias", "type": "ss", "server": "127.0.0.1", "port": 10001, "cipher": "aes-128-gcm", "password": "secret"},
		{"name": "JP 01", "type": "trojan", "server": "127.0.0.1", "port": 10002, "password": "secret"},
	}
	if err := writeConfig(path, proxies, []string{"US 01", "JP 01"}, []int{19001, 19002}, Options{ListenerPrefix: "test-probe"}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	for _, want := range []string{"listeners:", "proxy: US 01", "proxy: JP 01", "name: US alias", "listen: 127.0.0.1"} {
		if !strings.Contains(text, want) {
			t.Fatalf("probe config missing %q:\n%s", want, text)
		}
	}
	if strings.Count(text, "type: http") != 2 {
		t.Fatalf("probe config listeners = %d, want two", strings.Count(text, "type: http"))
	}
}

func TestSessionErrReportsPostReadinessProcessExitWithTailOutput(t *testing.T) {
	output := &limitedBuffer{limit: 16}
	_, _ = output.Write([]byte("discarded-prefix-fatal-tail"))
	process := &probeProcess{done: make(chan struct{}), waitErr: errors.New("exit status 2"), output: output}
	close(process.done)
	session := &Session{process: process}
	err := session.Err()
	if err == nil || !strings.Contains(err.Error(), "exit status 2") || !strings.Contains(err.Error(), "fatal-tail") || strings.Contains(err.Error(), "discarded-prefix") {
		t.Fatalf("session error = %v, want exit status and retained tail output", err)
	}
}

func TestSessionErrRejectsUnavailableReadinessListenerBeforeWaitCompletes(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	_ = listener.Close()
	process := &probeProcess{
		cmd:    &exec.Cmd{Process: &os.Process{Pid: os.Getpid()}},
		done:   make(chan struct{}),
		output: &limitedBuffer{limit: 128},
	}
	session := &Session{ports: []int{port}, process: process}
	err = session.Err()
	if err == nil || !strings.Contains(err.Error(), "lost 1 of 1 proxy probe listeners") {
		t.Fatalf("session error = %v, want unavailable listener infrastructure error", err)
	}
}

func TestReadyListenerCountRequiresEveryCandidateListener(t *testing.T) {
	first, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	second, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	secondPort := second.Addr().(*net.TCPAddr).Port
	ports := []int{first.Addr().(*net.TCPAddr).Port, secondPort}
	if got := readyListenerCount(ports); got != 2 {
		t.Fatalf("ready listeners = %d, want 2", got)
	}
	_ = second.Close()
	if got := readyListenerCount(ports); got != 1 {
		t.Fatalf("ready listeners after close = %d, want 1", got)
	}
}

func TestProxyReadinessRequiresSuccessfulForwarding(t *testing.T) {
	const target = "http://127.0.0.1:19000/"
	var ready atomic.Bool
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.String() != target {
			t.Errorf("readiness request = %s, want %s", r.URL, target)
		}
		if !ready.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer proxy.Close()
	port := proxy.Listener.Addr().(*net.TCPAddr).Port
	client := newProxyHTTPClient(port, time.Second, false)
	ctx := context.Background()
	if readyListenerCount([]int{port}) != 1 || proxyCanForward(ctx, client, target) {
		t.Fatal("listening socket without forwarding was treated as ready")
	}
	ready.Store(true)
	if !proxyCanForward(ctx, client, target) {
		t.Fatal("successful forwarding was not treated as ready")
	}
}

func TestGeneratedConfigPassesBundledMihomoValidation(t *testing.T) {
	if runtime.GOOS != "darwin" || runtime.GOARCH != "arm64" {
		t.Skip("bundled validation core is darwin-arm64")
	}
	corePath := filepath.Clean(filepath.Join("..", "..", "bin", "darwin-arm64", "mihomo-meta"))
	if _, err := os.Stat(corePath); err != nil {
		t.Skipf("bundled Mihomo core unavailable: %v", err)
	}
	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.yaml")
	proxies := []map[string]any{{
		"name": "US 01", "type": "ss", "server": "127.0.0.1", "port": 10001,
		"cipher": "aes-128-gcm", "password": "secret",
	}}
	if err := writeConfig(configPath, proxies, []string{"US 01", "DIRECT"}, []int{19001, 19002}, Options{ListenerPrefix: "test-probe"}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	output, err := exec.CommandContext(ctx, corePath, "-t", "-d", dir, "-f", configPath).CombinedOutput()
	if err != nil {
		t.Fatalf("mihomo rejected probe config: %v\n%s", err, output)
	}
}

func TestPacketSessionForwardsDIRECTAndCleansUp(t *testing.T) {
	if runtime.GOOS != "darwin" || runtime.GOARCH != "arm64" {
		t.Skip("bundled validation core is darwin-arm64")
	}
	corePath := filepath.Clean(filepath.Join("..", "..", "bin", "darwin-arm64", "mihomo-meta"))
	if _, err := os.Stat(corePath); err != nil {
		t.Skipf("bundled Mihomo core unavailable: %v", err)
	}
	endpoint, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer endpoint.Close()
	go func() {
		buffer := make([]byte, 1024)
		n, peer, err := endpoint.ReadFrom(buffer)
		if err == nil {
			_, _ = endpoint.WriteTo(buffer[:n], peer)
		}
	}()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	session, err := Start(ctx, []map[string]any{{
		"name": "unused", "type": "ss", "server": "127.0.0.1", "port": 10001,
		"cipher": "aes-128-gcm", "password": "secret",
	}}, []string{"DIRECT"}, Options{CorePath: corePath, RuntimeParent: t.TempDir(), PacketTargets: []string{endpoint.LocalAddr().String()}})
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	conn, err := session.DialPacketContext(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Write([]byte("UDP through DIRECT")); err != nil {
		t.Fatal(err)
	}
	buffer := make([]byte, 1024)
	n, err := conn.Read(buffer)
	if err != nil || string(buffer[:n]) != "UDP through DIRECT" {
		t.Fatalf("UDP reply = %q, %v", buffer[:n], err)
	}
	if err := session.Err(); err != nil {
		t.Fatalf("healthy UDP session = %v", err)
	}
	if _, err := session.HTTPClient(0, time.Second, false); err == nil {
		t.Fatal("UDP session accepted HTTP client")
	}
	if _, err := session.DialContext(ctx, 0, "example.org:443"); err == nil {
		t.Fatal("UDP session accepted CONNECT")
	}
	runtimeDir := session.process.runtimeDir
	session.Close()
	if _, err := os.Stat(runtimeDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("closed session directory still exists: %v", err)
	}
}

func TestRejectUnmatchedSession(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := writeConfig(path, nil, []string{"shadow-exit-0", "DIRECT"}, []int{8001, 8002}, Options{ListenerPrefix: "probe", RejectUnmatched: true}); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(b), "MATCH,REJECT") || strings.Contains(string(b), "MATCH,DIRECT") || !strings.Contains(string(b), "proxy: shadow-exit-0") {
		t.Fatalf("unsafe probe config: %v", err)
	}
}
