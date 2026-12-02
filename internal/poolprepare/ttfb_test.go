package poolprepare

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestHTTPFirstByteIncludesDialAndStopsBeforeHeadersFinish(t *testing.T) {
	releaseHeaders := make(chan struct{})
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodHead {
			t.Errorf("method = %s, want HEAD", r.Method)
		}
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		io.WriteString(conn, "HTTP/1.1 204 No Content\r\nX-Test: ")
		<-releaseHeaders
		io.WriteString(conn, "complete\r\n\r\n")
	}))
	defer server.Close()
	// Also release a stalled handler when the first-byte assertion fails.
	defer close(releaseHeaders)
	client := server.Client()
	transport := client.Transport.(*http.Transport).Clone()
	defer transport.CloseIdleConnections()
	const dialDelay = 40 * time.Millisecond
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		select {
		case <-time.After(dialDelay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return (&net.Dialer{}).DialContext(ctx, network, address)
	}
	client.Transport = transport
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	firstByte := make(chan struct{}, 1)
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotFirstResponseByte: func() {
		firstByte <- struct{}{}
	}})
	done := make(chan httpObservation, 1)
	go func() { done <- measureHTTPHead(ctx, client, server.URL) }()
	select {
	case <-firstByte:
	case <-ctx.Done():
		t.Fatal("no first-byte event while the server held back the remaining headers")
	}
	const headerDelay = 60 * time.Millisecond
	time.Sleep(headerDelay)
	releaseHeaders <- struct{}{}
	got := <-done
	if got.Error != "" || got.HTTPStatus != http.StatusNoContent || got.TTFBNS < int64(dialDelay) ||
		got.DurationMS-time.Duration(got.TTFBNS).Milliseconds() < headerDelay.Milliseconds()-5 {
		t.Fatalf("TTFB omitted dialing or included the remaining headers: %+v", got)
	}
}

func TestHTTPFirstByteTimeoutHasNoLatencySample(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer server.Close()
	client := server.Client()
	client.Timeout = 40 * time.Millisecond
	got := measureHTTPHead(t.Context(), client, server.URL)
	if got.Error != "timeout" || got.TTFBNS != 0 || got.HTTPStatus != 0 || got.CheckedAt.IsZero() {
		t.Fatalf("a timeout became a fast response: %+v", got)
	}
}

func TestRankByTTFBUsesBothEndpointsAndKeepsMissingSamplesLast(t *testing.T) {
	measured := []measurement{
		{index: 0, worstDoH: time.Millisecond},
		{index: 1, worstDoH: time.Millisecond, cloudflare: &httpObservation{TTFBNS: 1}},
		{index: 2, worstDoH: time.Millisecond, cloudflare: &httpObservation{TTFBNS: 50}, youtube: &httpObservation{TTFBNS: 120}},
		{index: 3, worstDoH: time.Second, cloudflare: &httpObservation{TTFBNS: 100}, youtube: &httpObservation{TTFBNS: 20}},
		{index: 4, worstDoH: time.Millisecond, cloudflare: &httpObservation{TTFBNS: 40}, youtube: &httpObservation{TTFBNS: 100}},
	}
	rankByTTFB(measured)
	var indices []int
	for _, entry := range measured {
		indices = append(indices, entry.index)
	}
	if !slices.Equal(indices, []int{4, 3, 2, 0, 1}) || summarizeTTFB(measured).Samples != 3 {
		t.Fatalf("TTFB rank = %v, summary = %+v", indices, summarizeTTFB(measured))
	}
}

func TestAutoHistoryMigratesDoHOnlyAndPersistsTTFBAndProbeAge(t *testing.T) {
	dir := t.TempDir()
	oldTime := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	// A real v2 document has no TTFB score or general probe timestamp.
	path := autoHistoryPath(dir)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"version":2,"nodes":{"exit":{"worst_doh_ns":100,"youtube":{"checked_at":"2026-11-01T00:00:00Z","http_status":204}}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	history, err := readAutoHistory(dir)
	if err != nil || history["exit"].LastProbedAt != oldTime || history["exit"].WorstTTFBNS != 0 {
		t.Fatalf("v2 migration = %+v, %v", history, err)
	}
	checkedAt := oldTime.Add(time.Hour)
	measured := measurement{worstDoH: time.Millisecond,
		cloudflare: &httpObservation{HTTPStatus: 204, TTFBNS: 300},
		youtube:    &httpObservation{HTTPStatus: 204, TTFBNS: 700},
	}
	history["exit"] = history["exit"].afterProbe(measured, checkedAt)
	failedAt := checkedAt.Add(time.Hour)
	history["exit"] = history["exit"].afterProbe(measurement{cloudflare: &httpObservation{Error: "timeout"}}, failedAt)
	if err := writeAutoHistory(dir, []autoCandidate{{fingerprint: "exit"}}, history); err != nil {
		t.Fatal(err)
	}
	saved, err := readAutoHistory(dir)
	got := saved["exit"]
	if err != nil || got.LastProbedAt != failedAt || got.WorstTTFBNS != 700 || got.ConsecutiveFailures != 1 ||
		got.Cloudflare.Error != "timeout" || got.YouTube.TTFBNS != 700 {
		t.Fatalf("TTFB/age/failure history was lost: %+v, %v", got, err)
	}
}
