package updatehttp

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestUpdateUsesOriginalURLThroughMihomoThenOrdinaryMirror(t *testing.T) {
	for _, proxyAvailable := range []bool{true, false} {
		t.Run(strconv.FormatBool(proxyAvailable), func(t *testing.T) {
			var proxyRequests, mirrorRequests atomic.Int32
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				proxyRequests.Add(1)
				if r.URL.Host != "release.invalid" {
					t.Errorf("unexpected proxy target %s", r.URL.Host)
				}
				if !proxyAvailable {
					w.WriteHeader(http.StatusBadGateway)
					return
				}
				if r.URL.Path == "/asset" {
					http.Redirect(w, r, "http://release.invalid/redirect", http.StatusFound)
					return
				}
				fmt.Fprint(w, "package")
			}))
			defer proxy.Close()
			mirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mirrorRequests.Add(1)
				fmt.Fprint(w, "package")
			}))
			defer mirror.Close()
			controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/configs" {
					t.Errorf("unexpected path %s", r.URL.Path)
				}
				fmt.Fprintf(w, `{"mixed-port":%d}`, proxy.Listener.Addr().(*net.TCPAddr).Port)
			}))
			defer controller.Close()
			config := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(config, []byte("external-controller: "+controller.Listener.Addr().String()+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			ctx, closeIdle, err := Prefer(t.Context(), config)
			if err != nil {
				t.Fatal(err)
			}
			defer closeIdle()
			var contents string
			for ctx, candidate := range Candidates(ctx, "http://release.invalid/asset", []string{mirror.URL}) {
				req, err := http.NewRequestWithContext(ctx, http.MethodGet, candidate, nil)
				if err != nil {
					t.Fatal(err)
				}
				res, err := Do(http.DefaultClient, req)
				if err != nil {
					t.Fatal(err)
				}
				body, err := io.ReadAll(res.Body)
				res.Body.Close()
				if err != nil {
					t.Fatal(err)
				}
				if res.StatusCode == http.StatusOK {
					contents = string(body)
					break
				}
			}
			if contents != "package" || (mirrorRequests.Load() == 0) != proxyAvailable || proxyRequests.Load() == 0 {
				t.Fatalf("contents %q, proxy requests %d, mirror requests %d", contents, proxyRequests.Load(), mirrorRequests.Load())
			}
			if proxyAvailable {
				var output strings.Builder
				if err := Fetch(t.Context(), config, "http://release.invalid/asset", &output); err != nil || output.String() != contents {
					t.Fatalf("LuCI origin fetch = %q, %v", output.String(), err)
				}
			}
		})
	}
}

func TestBodyDeadlineTracksProgress(t *testing.T) {
	for _, preferred := range []bool{true, false} {
		for _, stalls := range []bool{false, true} {
			t.Run(fmt.Sprintf("preferred=%t/stalls=%t", preferred, stalls), func(t *testing.T) {
				src := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					for range 8 {
						fmt.Fprint(w, "x")
						w.(http.Flusher).Flush()
						if stalls {
							<-r.Context().Done()
							return
						}
						time.Sleep(60 * time.Millisecond)
					}
				}))
				defer src.Close()
				ctx := t.Context()
				if preferred {
					ctx = context.WithValue(ctx, requestTransportKey{}, http.DefaultTransport)
				}
				req, err := http.NewRequestWithContext(ctx, http.MethodGet, src.URL, nil)
				if err != nil {
					t.Fatal(err)
				}
				resp, err := Do(&http.Client{Timeout: 300 * time.Millisecond}, req)
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				data, err := io.ReadAll(resp.Body)
				if stalls {
					if err == nil || IsProxyReadError(err) != preferred {
						t.Fatalf("expected idle timeout with matching transport, got %v", err)
					}
				} else if err != nil || string(data) != "xxxxxxxx" {
					t.Fatalf("progressing transfer ended early: %q, %v", data, err)
				}
			})
		}
	}
}
