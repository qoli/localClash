package poolprepare

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"localclash/internal/capability"
)

func mediaTestResponse(t *testing.T, req *http.Request) (string, *http.Response) {
	t.Helper()
	response := &http.Response{Request: req, Header: make(http.Header), StatusCode: http.StatusOK}
	var stage string
	var body io.Reader
	switch req.URL.Path {
	case "/watch":
		stage, body = "watch", strings.NewReader(`{"visitorData":"private-visitor"}`)
	case "/youtubei/v1/player":
		stage, body = "player", strings.NewReader(`{"playabilityStatus":{"status":"OK"},"streamingData":{"adaptiveFormats":[{"itag":315,"url":"https://edge.googlevideo.com/videoplayback?token=private-token"}]}}`)
	case "/videoplayback":
		var offset, end int
		if _, err := fmt.Sscanf(req.Header.Get("Range"), "bytes=%d-%d", &offset, &end); err != nil {
			t.Fatal(err)
		}
		stage = fmt.Sprintf("range_%d", offset/bulkBlockBytes+1)
		response.StatusCode = http.StatusPartialContent
		response.Header.Set("Content-Type", "video/webm")
		response.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", offset, end, 3*bulkBlockBytes))
		body = bytes.NewReader(make([]byte, bulkBlockBytes))
	default:
		t.Fatalf("unexpected media request path %s", req.URL.Path)
	}
	response.Body = io.NopCloser(body)
	return stage, response
}

type delayedMediaBody struct {
	io.ReadCloser
	delay time.Duration
	once  sync.Once
}

func (body *delayedMediaBody) Read(data []byte) (int, error) {
	body.once.Do(func() { time.Sleep(body.delay) })
	return body.ReadCloser.Read(data)
}

func TestBulkVideoDiscardsDownloadOnlyAfterSlowScoredRange(t *testing.T) {
	for _, slowStage := range []string{"range_1", "range_2"} {
		t.Run(slowStage, func(t *testing.T) {
			t.Parallel()
			// A real body read at less than 5 Mbps exercises the score and the
			// absence of the next HTTP request, rather than mocking the verdict.
			delay := time.Duration(float64(bulkBlockBytes) * 8 / (bulkHDMbps - 1) / 1e6 * float64(time.Second))
			var requested []string
			client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				stage, response := mediaTestResponse(t, req)
				requested = append(requested, stage)
				if stage == slowStage {
					response.Body = &delayedMediaBody{ReadCloser: response.Body, delay: delay}
				}
				return response, nil
			})}
			var logs bytes.Buffer
			trace := &bulkMediaTrace{candidate: "test-exit", output: &logs}
			ctx := context.WithValue(t.Context(), bulkMediaTraceKey{}, trace)
			rate, stage := measureBulkVideo(ctx, client)
			if slowStage == "range_2" {
				if rate >= bulkHDMbps || len(requested) != 4 {
					t.Fatalf("disqualified exit kept downloading: requests=%v rate=%v steps=%+v", requested, rate, trace.steps)
				}
			} else if rate < bulkHDMbps || len(requested) != 5 {
				t.Fatalf("slow warm-up changed admission: requests=%v rate=%v steps=%+v", requested, rate, trace.steps)
			}
			if stage != "" || len(trace.steps) != 5 {
				t.Fatalf("media result: rate=%v stage=%s steps=%+v", rate, stage, trace.steps)
			}
			last := trace.steps[4]
			if slowStage == "range_2" {
				if last.Stage != "range_3" || last.Outcome != "skipped" || last.Reason != "below_target" || last.Bytes != 0 {
					t.Fatalf("missing skipped download evidence: %+v", last)
				}
			} else if last.Outcome != "ok" {
				t.Fatalf("warm-up skipped a scored download: %+v", last)
			}
			for _, step := range trace.steps[2:4] {
				if step.Bytes != bulkBlockBytes || step.ThroughputMbps <= 0 || step.HTTPStatus != 206 {
					t.Fatalf("missing measured body evidence: %+v", step)
				}
			}
			if strings.Contains(logs.String(), "private-") || strings.Contains(logs.String(), "googlevideo.com") {
				t.Fatal("media timing logged private response data")
			}
		})
	}
}

type failedMediaBody struct{ err error }

func (body failedMediaBody) Read([]byte) (int, error) { return 0, body.err }
func (body failedMediaBody) Close() error             { return nil }

func TestBulkVideoRecordsExactFailureStageWithoutPrivateErrors(t *testing.T) {
	for _, stage := range []string{"watch", "player", "range_1", "range_2", "range_3"} {
		for _, failure := range []string{"request_timeout", "body_timeout", "canceled", "http_status"} {
			t.Run(stage+"/"+failure, func(t *testing.T) {
				client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					current, response := mediaTestResponse(t, req)
					if current == stage {
						switch failure {
						case "request_timeout":
							return nil, fmt.Errorf("private-token at %s: %w", req.URL, context.DeadlineExceeded)
						case "body_timeout":
							response.Body = failedMediaBody{fmt.Errorf("private-token body: %w", context.DeadlineExceeded)}
						case "canceled":
							response.Body = failedMediaBody{context.Canceled}
						case "http_status":
							response.StatusCode = http.StatusForbidden
						}
					}
					return response, nil
				})}
				var logs bytes.Buffer
				trace := &bulkMediaTrace{candidate: "test-exit", output: &logs}
				rate, result := measureBulkVideo(context.WithValue(t.Context(), bulkMediaTraceKey{}, trace), client)
				wantResult := "range"
				if stage == "watch" || stage == "player" {
					wantResult = "resolve"
				}
				last := trace.steps[len(trace.steps)-1]
				wantError := "timeout"
				if failure == "canceled" || failure == "http_status" {
					wantError = failure
				}
				if rate != 0 || result != wantResult || last.Stage != stage || last.Outcome != "error" || last.Error != wantError {
					t.Fatalf("lost failure boundary: rate=%v result=%s step=%+v", rate, result, last)
				}
				if strings.Contains(logs.String(), "private-") || strings.Contains(logs.String(), "googlevideo.com") || strings.Contains(logs.String(), "https://") {
					t.Fatal("media timing leaked response or error data")
				}
				var event capability.YouTubeProbeTiming
				decoder := json.NewDecoder(&logs)
				for range trace.steps {
					if err := decoder.Decode(&event); err != nil || event.Event != capability.YouTubeProbeTimingEvent || event.Candidate != "test-exit" || event.At.IsZero() {
						t.Fatalf("invalid live diagnostic event: %+v, %v", event, err)
					}
				}
			})
		}
	}
}

func TestBulkVideoActualClientTimeoutDuringBodyRead(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-req.Context().Done()
	}))
	defer server.Close()
	target, _ := url.Parse(server.URL)
	transport := &http.Transport{}
	defer transport.CloseIdleConnections()
	client := &http.Client{Timeout: 50 * time.Millisecond, Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		local := req.Clone(req.Context())
		local.URL.Scheme, local.URL.Host = target.Scheme, target.Host
		return transport.RoundTrip(local)
	})}
	trace := &bulkMediaTrace{}
	_, result := measureBulkVideo(context.WithValue(t.Context(), bulkMediaTraceKey{}, trace), client)
	if result != "resolve" || len(trace.steps) != 1 || trace.steps[0].Error != "timeout" || trace.steps[0].HTTPStatus != 200 || trace.steps[0].DurationMS < 40 {
		t.Fatalf("body deadline disappeared from diagnostics: result=%s steps=%+v", result, trace.steps)
	}
}
