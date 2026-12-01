package subscriptions

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"localclash/internal/mihomoapi"
)

func TestRefreshPrefersRunningMihomoProxy(t *testing.T) {
	for _, portKey := range []string{"mixed-port", "port"} {
		t.Run(portKey, func(t *testing.T) {
			var proxied atomic.Int32
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("X-Test-Proxy") != "yes" {
					t.Error("subscription bypassed the available Mihomo proxy")
				}
				if r.Header.Get("Proxy-Authorization") != "" || r.Header.Get("Authorization") != "" {
					t.Error("proxy or controller credentials reached the subscription origin")
				}
				if r.Proto != "HTTP/1.1" || r.Header.Get("User-Agent") != DefaultUserAgent {
					t.Error("proxy changed the subscription protocol or User-Agent")
				}
				fmt.Fprint(w, "proxies:\n- {name: proxied, type: ss}\n")
			}))
			defer origin.Close()
			proxy := newSubscriptionTestProxy(t, func(r *http.Request) {
				proxied.Add(1)
				want := "Basic " + base64.StdEncoding.EncodeToString([]byte("proxy-user:proxy-password"))
				if r.Header.Get("Proxy-Authorization") != want {
					t.Error("Mihomo proxy authentication missing")
				}
			})
			paths := writeRefreshConfig(t, []Source{{URI: origin.URL + "?token=secret-token"}})
			writeSubscriptionProxyController(t, paths, map[string]any{
				portKey: testSubscriptionProxyPort(t, proxy), "authentication": []string{"proxy-user"},
			})
			var events []StageEvent
			result, err := Refresh(t.Context(), RefreshOptions{
				ConfigPath: paths.config, RuntimeDir: paths.runtimeDir, MergedPath: paths.merged,
				OnStage: func(event StageEvent) { events = append(events, event) },
			})
			if err != nil {
				t.Fatal(err)
			}
			if proxied.Load() != 1 || result.Merged.ProxiesCount != 1 {
				t.Fatalf("proxy requests = %d, merged proxies = %d", proxied.Load(), result.Merged.ProxiesCount)
			}
			if got := findStageEvent(t, events, "fetch_subscription_response", "done").Fields["connection_route"]; got != "mihomo_proxy" {
				t.Fatalf("connection route = %v", got)
			}
			assertSubscriptionProxySecretsMasked(t, events)
		})
	}
}

func TestRefreshUnavailableMihomoUsesOriginalTransport(t *testing.T) {
	for _, mode := range []string{"no config", "controller stopped", "proxy disabled", "proxy stopped", "proxy 407", "proxy 502", "proxy 503", "proxy 504", "proxy stalled"} {
		t.Run(mode, func(t *testing.T) {
			var requests atomic.Int32
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				fmt.Fprint(w, "proxies:\n- {name: fallback, type: ss}\n")
			}))
			defer origin.Close()
			paths := writeRefreshConfig(t, []Source{{URI: origin.URL}})
			if mode != "no config" {
				proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if mode == "proxy stalled" {
						<-r.Context().Done()
						return
					}
					var status int
					fmt.Sscanf(mode, "proxy %d", &status)
					if status == 0 {
						status = http.StatusBadGateway
					}
					w.WriteHeader(status)
				}))
				defer proxy.Close()
				port := testSubscriptionProxyPort(t, proxy)
				if mode == "proxy disabled" {
					port = 0
				}
				controller := writeSubscriptionProxyController(t, paths, map[string]any{"mixed-port": port})
				if mode == "controller stopped" {
					controller.Close()
				}
				if mode == "proxy stopped" {
					proxy.Close()
				}
			}
			var events []StageEvent
			result, err := Refresh(t.Context(), RefreshOptions{
				ConfigPath: paths.config, RuntimeDir: paths.runtimeDir, MergedPath: paths.merged,
				OnStage: func(event StageEvent) { events = append(events, event) },
			})
			if err != nil {
				t.Fatal(err)
			}
			if requests.Load() != 1 || result.Merged.ProxiesCount != 1 || len(result.Warnings) != 0 {
				t.Fatalf("fallback requests = %d, result = %+v", requests.Load(), result)
			}
			if got := findStageEvent(t, events, "fetch_subscription_response", "done").Fields["connection_route"]; got != "default" {
				t.Fatalf("connection route = %v, want original transport", got)
			}
		})
	}
}

func TestRefreshProxyFallbackPreservesEnvironmentTransport(t *testing.T) {
	var environmentRequests atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "proxies:\n- {name: environment, type: ss}\n")
	}))
	defer origin.Close()
	environmentProxy := newSubscriptionTestProxy(t, func(*http.Request) { environmentRequests.Add(1) })
	preferred := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer preferred.Close()
	paths := writeRefreshConfig(t, []Source{{URI: origin.URL}})
	writeSubscriptionProxyController(t, paths, map[string]any{"mixed-port": testSubscriptionProxyPort(t, preferred)})
	proxyURL, _ := url.Parse(environmentProxy.URL)
	originalTransport := http.DefaultTransport
	transport := originalTransport.(*http.Transport).Clone()
	transport.Proxy = http.ProxyURL(proxyURL)
	http.DefaultTransport = transport
	t.Cleanup(func() { http.DefaultTransport = originalTransport; transport.CloseIdleConnections() })
	_, err := Refresh(t.Context(), RefreshOptions{ConfigPath: paths.config, RuntimeDir: paths.runtimeDir, MergedPath: paths.merged})
	if err != nil {
		t.Fatal(err)
	}
	if got := environmentRequests.Load(); got != 1 {
		t.Fatalf("original proxy requests = %d, want one subscription request and no controller requests", got)
	}
}

func TestRefreshProxyOriginErrorDoesNotRetryOriginalPath(t *testing.T) {
	var requests atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer origin.Close()
	proxy := newSubscriptionTestProxy(t, func(*http.Request) {})
	paths := writeRefreshConfig(t, []Source{{URI: origin.URL}})
	writeSubscriptionProxyController(t, paths, map[string]any{"mixed-port": testSubscriptionProxyPort(t, proxy)})
	_, err := Refresh(t.Context(), RefreshOptions{ConfigPath: paths.config, RuntimeDir: paths.runtimeDir, MergedPath: paths.merged})
	if err == nil || !strings.Contains(err.Error(), "HTTP 401") || requests.Load() != 1 {
		t.Fatalf("error = %v, origin requests = %d; expected original source error without a direct retry", err, requests.Load())
	}
}

func TestRefreshProxyCancellationDoesNotRetryOriginalPath(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var requests atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
	}))
	defer origin.Close()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cancel()
		<-r.Context().Done()
	}))
	defer proxy.Close()
	paths := writeRefreshConfig(t, []Source{{URI: origin.URL}})
	writeSubscriptionProxyController(t, paths, map[string]any{"mixed-port": testSubscriptionProxyPort(t, proxy)})
	_, err := Refresh(ctx, RefreshOptions{ConfigPath: paths.config, RuntimeDir: paths.runtimeDir, MergedPath: paths.merged})
	if err != context.Canceled || requests.Load() != 0 {
		t.Fatalf("error = %v, direct requests = %d; cancellation must not fall back", err, requests.Load())
	}
}

func TestRefreshProxyAvailabilityTimeoutDoesNotLimitResponseBody(t *testing.T) {
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
			t.Error("proxy response body was canceled after availability was confirmed")
			return
		case <-time.After(mihomoapi.DefaultTimeout + 100*time.Millisecond):
		}
		fmt.Fprint(w, "proxies:\n- {name: slow-body, type: ss}\n")
	}))
	defer proxy.Close()
	paths := writeRefreshConfig(t, []Source{{URI: "http://subscription.invalid/sub"}})
	writeSubscriptionProxyController(t, paths, map[string]any{"mixed-port": testSubscriptionProxyPort(t, proxy)})
	result, err := Refresh(t.Context(), RefreshOptions{ConfigPath: paths.config, RuntimeDir: paths.runtimeDir, MergedPath: paths.merged})
	if err != nil || result.Merged.ProxiesCount != 1 {
		t.Fatalf("slow body refresh = %+v, error = %v", result, err)
	}
}

func TestRefreshProxySupportsHTTPSAndRangeRecovery(t *testing.T) {
	for _, handshakeDelay := range []time.Duration{0, mihomoapi.DefaultTimeout + 100*time.Millisecond} {
		t.Run(fmt.Sprintf("HTTPS CONNECT handshake %s", handshakeDelay), func(t *testing.T) {
			origin := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Proto != "HTTP/1.1" {
					t.Errorf("protocol = %s", r.Proto)
				}
				fmt.Fprint(w, "proxies:\n- {name: https, type: ss}\n")
			}))
			origin.TLS = &tls.Config{GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
				time.Sleep(handshakeDelay)
				return nil, nil
			}}
			origin.StartTLS()
			defer origin.Close()
			originalTransport := http.DefaultTransport
			http.DefaultTransport = origin.Client().Transport
			t.Cleanup(func() { http.DefaultTransport = originalTransport })
			var tunnels atomic.Int32
			proxy := newSubscriptionTestProxy(t, func(r *http.Request) {
				if r.Method == http.MethodConnect {
					tunnels.Add(1)
				}
			})
			paths := writeRefreshConfig(t, []Source{{URI: origin.URL}})
			writeSubscriptionProxyController(t, paths, map[string]any{"mixed-port": testSubscriptionProxyPort(t, proxy)})
			var events []StageEvent
			if _, err := Refresh(t.Context(), RefreshOptions{
				ConfigPath: paths.config, RuntimeDir: paths.runtimeDir, MergedPath: paths.merged,
				OnStage: func(event StageEvent) { events = append(events, event) },
			}); err != nil {
				t.Fatal(err)
			}
			if got := findStageEvent(t, events, "fetch_subscription_response", "done").Fields["connection_route"]; got != "mihomo_proxy" {
				t.Fatalf("HTTPS route = %v; TLS handshake must retain its original timeout", got)
			}
			if tunnels.Load() != 1 {
				t.Fatalf("proxy CONNECT tunnels = %d, want 1", tunnels.Load())
			}
		})
	}
	t.Run("Range recovery", func(t *testing.T) {
		origin := newTruncatedRangeServer(t, largeSubscriptionBody(1800), "success")
		defer origin.Close()
		var rangeRequests atomic.Int32
		proxy := newSubscriptionTestProxy(t, func(r *http.Request) {
			if r.Header.Get("Range") != "" {
				rangeRequests.Add(1)
			}
		})
		paths := writeRefreshConfig(t, []Source{{URI: origin.URL}})
		writeSubscriptionProxyController(t, paths, map[string]any{"mixed-port": testSubscriptionProxyPort(t, proxy)})
		result, err := Refresh(t.Context(), RefreshOptions{ConfigPath: paths.config, RuntimeDir: paths.runtimeDir, MergedPath: paths.merged})
		if err != nil {
			t.Fatal(err)
		}
		if rangeRequests.Load() < 3 || result.Merged.ProxiesCount != 1800 {
			t.Fatalf("proxied ranges = %d, proxies = %d", rangeRequests.Load(), result.Merged.ProxiesCount)
		}
	})
}

func writeSubscriptionProxyController(t *testing.T, paths refreshPaths, config map[string]any) *httptest.Server {
	t.Helper()
	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/configs" || r.Header.Get("Authorization") != "Bearer controller-secret" || r.Header.Get("X-Test-Proxy") != "" {
			t.Error("controller discovery must use its credentials and bypass proxy transports")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(config)
	}))
	t.Cleanup(controller.Close)
	path := filepath.Join(paths.dir, ".runtime", "mihomo", "config.yaml")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	// This deliberately stale port must not override the live controller state.
	data := fmt.Sprintf("external-controller: %s\nsecret: controller-secret\nmixed-port: 1\nauthentication:\n- proxy-user:proxy-password\n", controller.Listener.Addr())
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	return controller
}

func newSubscriptionTestProxy(t *testing.T, observe func(*http.Request)) *httptest.Server {
	t.Helper()
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	t.Cleanup(transport.CloseIdleConnections)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		observe(r)
		if r.Method == http.MethodConnect {
			upstream, err := net.DialTimeout("tcp", r.Host, time.Second)
			if err != nil {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			defer upstream.Close()
			client, buffered, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			defer client.Close()
			_, _ = io.WriteString(client, "HTTP/1.1 200 Connection Established\r\n\r\n")
			go func() { _, _ = io.Copy(upstream, buffered); _ = upstream.Close() }()
			_, _ = io.Copy(client, upstream)
			return
		}
		forward := r.Clone(r.Context())
		forward.RequestURI = ""
		forward.Header.Del("Proxy-Authorization")
		forward.Header.Set("X-Test-Proxy", "yes")
		response, err := transport.RoundTrip(forward)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer response.Body.Close()
		for key, values := range response.Header {
			w.Header()[key] = values
		}
		w.WriteHeader(response.StatusCode)
		_, _ = io.Copy(w, response.Body)
	}))
	t.Cleanup(proxy.Close)
	return proxy
}

func testSubscriptionProxyPort(t *testing.T, server *httptest.Server) int {
	t.Helper()
	return server.Listener.Addr().(*net.TCPAddr).Port
}

func assertSubscriptionProxySecretsMasked(t *testing.T, events []StageEvent) {
	t.Helper()
	data, err := json.Marshal(events)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"secret-token", "controller-secret", "proxy-user", "proxy-password"} {
		if strings.Contains(string(data), secret) {
			t.Fatalf("stage events exposed %s", secret)
		}
	}
}
