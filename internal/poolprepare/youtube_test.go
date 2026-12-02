package poolprepare

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"

	"localclash/internal/poolcontract"
)

func TestYouTubeWarmRanges(t *testing.T) {
	for _, mode := range []string{"complete", "short", "wrong-range", "html", "forbidden", "untrusted-redirect"} {
		t.Run(mode, func(t *testing.T) {
			part := 0
			client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				res := &http.Response{Request: req, Header: make(http.Header), StatusCode: 200}
				var body io.Reader
				switch req.URL.Path {
				case "/watch":
					body = strings.NewReader(`{"visitorData":"anonymous"}`)
				case "/youtubei/v1/player":
					if req.Header.Get("X-Goog-Visitor-Id") != "anonymous" {
						t.Fatal("missing visitor context")
					}
					body = strings.NewReader(`{"playabilityStatus":{"status":"OK"},"streamingData":{"adaptiveFormats":[{"itag":315,"url":"https://first.googlevideo.com/videoplayback"}]}}`)
				case "/videoplayback":
					if req.URL.Host == "first.googlevideo.com" {
						res.StatusCode = 302
						redirect := "https://edge.googlevideo.com/videoplayback"
						if mode == "untrusted-redirect" {
							redirect = "https://example.org/videoplayback"
						}
						res.Header.Set("Location", redirect)
						body = strings.NewReader("")
						break
					}
					if req.URL.Host != "edge.googlevideo.com" {
						t.Fatal("unexpected redirect was followed")
					}
					offset := part * bulkBlockBytes
					if req.Header.Get("Range") != fmt.Sprintf("bytes=%d-%d", offset, offset+bulkBlockBytes-1) {
						t.Fatal("range did not advance")
					}
					part++
					res.StatusCode = 206
					res.Header.Set("Content-Type", "video/webm")
					res.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", offset, offset+bulkBlockBytes-1, 3*bulkBlockBytes))
					size := bulkBlockBytes
					if part == 2 {
						switch mode {
						case "wrong-range":
							res.Header.Set("Content-Range", "bytes 0-1/2")
						case "short":
							size--
						case "html":
							res.Header.Set("Content-Type", "text/html")
						case "forbidden":
							res.StatusCode = 403
						}
					}
					body = bytes.NewReader(make([]byte, size))
				default:
					t.Fatalf("unexpected request %s", req.URL.Path)
				}
				res.Body = io.NopCloser(body)
				return res, nil
			})}
			rate, stage := measureBulkVideo(t.Context(), client)
			if mode == "complete" {
				if rate <= 0 || stage != "" || part != 3 {
					t.Fatalf("rate=%v stage=%s parts=%d", rate, stage, part)
				}
			} else if rate != 0 || stage != "range" {
				t.Fatalf("invalid sample received score %v, stage %s", rate, stage)
			}
		})
	}
}

func TestBulkThroughputStabilityTiers(t *testing.T) {
	tiers := []bulkObservation{{Mbps: 21, PreviousMbps: 24}, {Mbps: 8, PreviousMbps: 40}, {Mbps: 45}, {Mbps: 8}, {Mbps: 2}}
	if !slices.IsSortedFunc(tiers, func(a, b bulkObservation) int {
		return int(10 * (poolcontract.BulkWeight(b.tier()) - poolcontract.BulkWeight(a.tier())))
	}) {
		t.Fatal("unstable tier outranks consistently sustained tier")
	}
}

func TestYouTubeBootstrapPreservesAliasesWithoutClaimingQualification(t *testing.T) {
	proxies := []map[string]any{{"name": "relay", "type": "ss", "server": "relay.example"}}
	var names []string
	for i := range 60 {
		name := fmt.Sprintf("alias-%02d", i)
		names = append(names, name)
		proxies = append(proxies, map[string]any{"name": name, "type": "ss", "server": "exit.example", "dialer-proxy": "relay"})
	}
	input, err := poolcontract.NewInput(proxies)
	if err != nil {
		t.Fatal(err)
	}
	pool, _ := poolcontract.Lookup(poolcontract.BulkCapability)
	runtimeDir := t.TempDir()
	result, err := Qualify(t.Context(), pool, input, Options{RuntimeDir: runtimeDir})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(result.Qualified, names) || result.Phase != "bootstrap" || result.Selection.Stage != "bootstrap" || result.BulkQuality.UsedAllFallback || result.Selection.FallbackCount != 0 || result.Probed != 0 || result.ObservedQualifiedCount != 0 || result.RetainedCount != len(names) {
		t.Fatalf("unfiltered pool lost exits or claimed measurements: %+v", result)
	}
	_, published, err := poolcontract.ResultProviderData(pool, input, result)
	if err != nil || len(published) != len(names) || published[59] != "YT/reserve alias-59" {
		t.Fatalf("wrong fallback publication: %v, %v", published, err)
	}
	data, err := os.ReadFile(bulkProbeEvidencePath(runtimeDir))
	if err != nil {
		t.Fatal(err)
	}
	var evidence autoProbeEvidence
	if err := json.Unmarshal(data, &evidence); err != nil || evidence.Phase != "bootstrap" || evidence.Result.Phase != "bootstrap" {
		t.Fatalf("bootstrap recorded as measured qualification: %+v, %v", evidence, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if canceled, err := Qualify(ctx, pool, input, Options{RuntimeDir: runtimeDir}); !errors.Is(err, context.Canceled) || canceled.Selection != nil {
		t.Fatalf("canceled initialization produced bootstrap publication: %+v, %v", canceled, err)
	}
	if after, err := os.ReadFile(bulkProbeEvidencePath(runtimeDir)); err != nil || !bytes.Equal(data, after) {
		t.Fatalf("cancellation overwrote previous evidence: %v", err)
	}
}
