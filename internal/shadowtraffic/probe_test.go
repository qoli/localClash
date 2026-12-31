package shadowtraffic

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"localclash/internal/logarchive"
	"localclash/internal/mihomoapi"
)

type localTunnel struct{ addr string }

func (l localTunnel) DialContext(ctx context.Context, i int, addr string) (net.Conn, error) {
	if i != 0 || addr != "github.com:443" {
		return nil, errors.New("unexpected target")
	}
	return (&net.Dialer{}).DialContext(ctx, "tcp", l.addr)
}

func TestPublicResource(t *testing.T) {
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), DNSNames: []string{github}, NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour)}
	raw, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, pub, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(raw)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(cert)
	for _, tc := range []struct {
		status     int
		body, want string
	}{
		{200, "000eversion 2\n0000", "ok"},
		{200, "001e# service=git-upload-pack\n0000000eversion 2\n0028agent=git/github-b3846aa8ef1f-Linux\n0013ls-refs=unborn\n0027fetch=shallow wait-for-done filter\n0012server-option\n0017object-format=sha1\n0000", "ok"},
		{200, "001e# service=git-upload-pack\n000eversion 2\n0000", "body"},
		{200, "001e# service=git-upload-pack\n0000000eversion 1\n0000", "body"},
		{200, "001e# service=git-upload-pack\n0000000eversion 2\n", "body"},
		{302, "", "http"}, {429, "", "http"}, {200, "portal", "body"},
		{200, strings.Repeat("x", maxTransfer), "body"},
	} {
		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Host != github || r.Method != "GET" || r.RequestURI != profiles[github].path || r.Header.Get("Git-Protocol") != "version=2" || r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") != "" {
				t.Error("unexpected request")
			}
			w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
			w.Header().Set("Location", "https://example.invalid")
			w.WriteHeader(tc.status)
			io.WriteString(w, tc.body)
		}))
		srv.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{raw}, PrivateKey: key}}}
		srv.StartTLS()
		r := probe(t.Context(), localTunnel{srv.Listener.Addr().String()}, 0, github, &tls.Config{RootCAs: roots})
		srv.Close()
		if r.Outcome != tc.want || r.Status != tc.status || r.Bytes <= 0 || r.Bytes > maxTransfer {
			t.Fatalf("%+v", r)
		}
	}
	if r := probe(t.Context(), nil, 0, "unknown", nil); r.Outcome != "denied" {
		t.Fatal(r)
	}
}

func TestControllerStream(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.RequestURI() != "/logs?level=debug" || r.Header.Get("Authorization") != "Bearer test-token" {
			t.Error("unexpected controller request")
		}
		for _, v := range []string{"other", event(time.Now().UTC())} {
			json.NewEncoder(w).Encode(map[string]string{"type": "debug", "payload": v})
		}
	}))
	defer srv.Close()
	c, err := mihomoapi.New(srv.Listener.Addr().String(), "test-token")
	if err != nil {
		t.Fatal(err)
	}
	p := policy(t)
	calls := 0
	err = logarchive.StreamTraffic(t.Context(), c, func(r logarchive.Record) {
		calls++
		if _, ok := p.Parse(r.Message, r.ReceivedAt); !ok {
			t.Error("lost demand")
		}
	})
	if !errors.Is(err, io.EOF) || calls != 1 {
		t.Fatal(err, calls)
	}
}

// The only upstream is a loopback CONNECT stub. It never forwards.
func TestIsolatedCoreUsesSelectedExit(t *testing.T) {
	core, _ := filepath.Abs("../../bin/darwin-arm64/mihomo-meta")
	if _, err := os.Stat(core); err != nil || runtime.GOOS != "darwin" || runtime.GOARCH != "arm64" {
		t.Skip("local Darwin probe core unavailable")
	}
	hit := make(chan string, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case hit <- r.Method + " " + r.Host:
		default:
		}
		w.WriteHeader(http.StatusForbidden)
	}))
	defer upstream.Close()
	exit := Candidate{Definition: map[string]any{"name": "original", "type": "http", "server": "127.0.0.1", "port": upstream.Listener.Addr().(*net.TCPAddr).Port}}
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	results, err := execute(ctx, core, dir, []job{{host: github, exit: exit}})
	if err != nil || len(results) != 1 || results[0].Outcome == "ok" {
		t.Fatal(results, err)
	}
	select {
	case target := <-hit:
		if target != "CONNECT github.com:443" {
			t.Fatal(target)
		}
	default:
		t.Fatal("did not use configured exit")
	}
	if files, err := os.ReadDir(dir); err != nil || len(files) != 0 {
		t.Fatal("private runtime not cleaned up")
	}
}

func TestWorkerFromLiveDemandToReport(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/logs" {
			t.Error("unexpected controller request")
		}
		json.NewEncoder(w).Encode(map[string]string{"type": "debug", "payload": event(time.Now().UTC())})
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer srv.Close()
	client, err := mihomoapi.New(srv.Listener.Addr().String(), "")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	id := strings.Repeat("b", 64)
	w := Worker{Dir: dir, Policy: policy(t), Inventory: func(context.Context) ([]Candidate, error) { return []Candidate{{ID: id, Main: true}}, nil }}
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	w.runBatch = func(_ context.Context, _, _ string, jobs []job) ([]Result, error) {
		if len(jobs) != 1 || jobs[0].host != github || jobs[0].exit.ID != id {
			t.Fatal("unexpected job")
		}
		cancel()
		return []Result{{At: time.Now().UTC(), Outcome: "ok", Bytes: 1234}}, nil
	}
	if err := w.Run(ctx, client); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	s, err := Report(dir, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	d := s.Hosts[github]
	if s.Charged != 1234 || len(d.Quality[id]) != 1 || !d.Quality[id][0].Main || d.Summary.Across.Unknown != 1 || d.Ranking.Across != nil {
		t.Fatal("premature recommendation or missing measurement")
	}
}
