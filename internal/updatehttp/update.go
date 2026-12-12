// Package updatehttp prefers the running Mihomo listener for update downloads.
package updatehttp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"net/http"
	"os"
	"strconv"
	"time"

	"localclash/internal/mihomoapi"
)

type preferredTransportKey struct{}
type requestTransportKey struct{}

// Prefer discovers the listener using a direct controller request. Only the
// actual release request establishes that the listener can forward to the origin.
func Prefer(ctx context.Context, config string) (context.Context, func(), error) {
	controller, err := mihomoapi.NewFromConfig(config)
	if err != nil {
		return ctx, nil, fmt.Errorf("Mihomo controller configuration unavailable")
	}
	direct := http.DefaultTransport.(*http.Transport).Clone()
	direct.Proxy = nil
	defer direct.CloseIdleConnections()
	controller.HTTPClient = &http.Client{Transport: direct}
	proxy, reason, err := controller.HTTPProxy(ctx, config)
	if err != nil || proxy == nil {
		return ctx, nil, fmt.Errorf("update proxy unavailable: %s", reason)
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = http.ProxyURL(proxy)
	return context.WithValue(ctx, preferredTransportKey{}, transport), transport.CloseIdleConnections, nil
}

// Candidates leaves the ordinary mirror and origin attempts on their original transport.
func Candidates(ctx context.Context, origin string, fallback []string) iter.Seq2[context.Context, string] {
	return func(yield func(context.Context, string) bool) {
		if proxy, ok := ctx.Value(preferredTransportKey{}).(*http.Transport); ok {
			if !yield(context.WithValue(ctx, requestTransportKey{}, proxy), origin) {
				return
			}
		}
		for _, url := range fallback {
			if !yield(ctx, url) {
				return
			}
		}
	}
}

type responseBody struct {
	io.ReadCloser
	proxy   bool
	cancel  context.CancelFunc
	idle    *time.Timer
	timeout time.Duration
}

// Distinguish a failed preferred transport from an invalid artifact or a write error.
type readError struct{ error }

func (e readError) Unwrap() error { return e.error }

func IsProxyReadError(err error) bool {
	var transportError readError
	return errors.As(err, &transportError)
}

func (b responseBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 {
		b.idle.Reset(b.timeout)
	}
	if b.proxy && err != nil && err != io.EOF {
		return n, readError{err}
	}
	return n, err
}

func (b responseBody) Close() error {
	b.idle.Stop()
	b.cancel()
	return b.ReadCloser.Close()
}

func Do(client *http.Client, req *http.Request) (*http.Response, error) {
	proxy, preferred := req.Context().Value(requestTransportKey{}).(*http.Transport)
	routed := *client
	if preferred {
		routed.Transport = proxy
	}
	routed.Timeout = 0
	ctx, cancel := context.WithCancel(req.Context())
	// Bound connection, CONNECT, TLS and redirect/header stalls independently
	// of body size. After headers, bound inactivity instead of total transfer time.
	timer := time.AfterFunc(mihomoapi.DefaultTimeout, cancel)
	resp, err := routed.Do(req.WithContext(ctx))
	withinDeadline := timer.Stop()
	if err != nil {
		cancel()
		if !preferred {
			if !withinDeadline && req.Context().Err() == nil {
				return nil, fmt.Errorf("download timed out waiting for headers from %s", req.URL.Hostname())
			}
			return nil, err
		}
		fmt.Fprintf(os.Stderr, "download: mihomo_proxy host=%s failed before headers\n", req.URL.Hostname())
		if ctxErr := req.Context().Err(); ctxErr != nil {
			return nil, ctxErr
		}
		if !withinDeadline {
			return nil, fmt.Errorf("Mihomo proxy timed out waiting for response headers from %s", req.URL.Hostname())
		}
		return nil, fmt.Errorf("Mihomo proxy request to %s failed before headers", req.URL.Hostname())
	}
	if preferred {
		fmt.Fprintf(os.Stderr, "download: mihomo_proxy host=%s status=%d\n", req.URL.Hostname(), resp.StatusCode)
	}
	body := responseBody{proxy: preferred, ReadCloser: resp.Body, cancel: cancel, timeout: client.Timeout}
	if body.timeout == 0 {
		seconds, err := strconv.Atoi(os.Getenv("LOCALCLASH_HTTP_TIMEOUT"))
		if err != nil || seconds <= 0 {
			seconds = 45
		}
		body.timeout = time.Duration(seconds) * time.Second
	}
	body.idle = time.AfterFunc(body.timeout, cancel)
	resp.Body = body
	return resp, nil
}

// Fetch streams a single origin through Mihomo for the LuCI bootstrap downloader.
// LuCI owns its deadline, fallback selection, verification and atomic installation.
func Fetch(ctx context.Context, config, url string, output io.Writer) error {
	ctx, closeIdle, err := Prefer(ctx, config)
	if err != nil {
		return err
	}
	defer closeIdle()
	ctx = context.WithValue(ctx, requestTransportKey{}, ctx.Value(preferredTransportKey{}))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := Do(http.DefaultClient, req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("update source returned HTTP %d", resp.StatusCode)
	}
	_, err = io.Copy(output, resp.Body)
	return err
}
