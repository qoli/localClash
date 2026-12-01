package poolprepare

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"localclash/internal/capability"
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

func TestBulkRotationAndStability(t *testing.T) {
	early := time.Unix(1, 0)
	nodes := []autoCandidate{{name: "steady"}, {name: "unseen"}, {name: "old failure"}}
	history := map[string]bulkObservation{"steady": {Checked: early, Mbps: 25, PreviousMbps: 22}, "old failure": {Checked: early}}
	next := bulkCandidates(nodes, history)
	if len(next) != 2 || next[0].name != "steady" || next[1].name != "unseen" {
		t.Fatalf("short subscription rotation: %+v", next)
	}
	if got := bulkCandidates(nodes[:1], history); len(got) != 1 || got[0].name != "steady" {
		t.Fatal("small completed subscription stopped rechecking")
	}
	for i := 0; i < bulkBootstrapProbeCount; i++ {
		name := fmt.Sprint(i)
		nodes = append(nodes, autoCandidate{name: name})
		history[name] = bulkObservation{Checked: early.Add(time.Hour), Mbps: 10}
	}
	if cold := bulkCandidates(nodes, nil); len(cold) != bulkBootstrapProbeCount {
		t.Fatal("cold start size", len(cold))
	}
	next = bulkCandidates(nodes, history)
	if len(next) != 2 || next[0].name != "steady" || next[1].name != "unseen" {
		t.Fatalf("full pool rotation: %+v", next)
	}
	tiers := []bulkObservation{{Mbps: 21, PreviousMbps: 24}, {Mbps: 8, PreviousMbps: 40}, {Mbps: 45}, {Mbps: 8}, {Mbps: 2}}
	if !slices.IsSortedFunc(tiers, func(a, b bulkObservation) int {
		return int(10 * (poolcontract.BulkWeight(b.tier()) - poolcontract.BulkWeight(a.tier())))
	}) {
		t.Fatal("unstable tier outranks consistently sustained tier")
	}
}

func TestYouTubeSelectionUsesQualificationFloorInsteadOfThirtyReserves(t *testing.T) {
	var nodes []autoCandidate
	var names []string
	history := map[string]bulkObservation{}
	for i := 0; i < 60; i++ {
		name := fmt.Sprint(i)
		names = append(names, name)
		nodes = append(nodes, autoCandidate{name: name})
		history[name] = bulkObservation{Mbps: 2 + float64(i)/100}
	}
	definition, err := definitionFor(poolcontract.BulkCapability, Options{EnhancedFilter: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, measured := range []int{0, 7, 8, 12, len(names)} {
		t.Run(fmt.Sprint(measured), func(t *testing.T) {
			for i, name := range names {
				history[name] = bulkObservation{Mbps: 2 + float64(i)/100}
				if i < measured {
					history[name] = bulkObservation{Mbps: 30, PreviousMbps: 28}
				}
			}
			definition.Prefilter = prefilterFunc(func(context.Context, ProbeRequest) (ProbeReport, error) {
				return bulkProbeReport(capability.Result{Profile: poolcontract.BulkCapability, Probed: len(names),
					ObservedQualifiedCount: measured, UnavailableCount: len(names) - measured, BulkQuality: &capability.BulkQuality{}}, nodes, history), nil
			})
			result, err := runPrefilter(t.Context(), ProbeRequest{Names: names}, definition)
			want := names[:measured]
			if measured < 8 {
				want = names
			} else {
				want = want[:min(len(want), poolcontract.QualifiedLimit)]
			}
			reserves := 0
			if measured < 8 {
				reserves = len(names) - measured
			}
			if err != nil || !slices.Equal(result.Qualified, want) || result.QualifiedCount != len(want) ||
				result.BulkQuality.Measured != measured || result.BulkQuality.Reserves != reserves ||
				result.BulkQuality.UsedAllFallback != (measured < 8) {
				t.Fatalf("unexpected selected members or evidence: %+v, %v", result, err)
			}
			if measured < 8 && result.BulkTiers["59"] != "reserve" {
				t.Fatal("unqualified admitted member lacks its reserve marker")
			}
		})
	}
}

func TestYouTubeBasicQualificationPreservesAliasesAndExcludesHelpers(t *testing.T) {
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
	result, err := Qualify(t.Context(), pool, input, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(result.Qualified, names) || result.Selection.Stage != StageAll || result.Probed != 0 || result.ObservedQualifiedCount != 0 || result.RetainedCount != len(names) {
		t.Fatalf("unfiltered pool lost exits or claimed measurements: %+v", result)
	}
	_, published, err := poolcontract.ResultProviderData(pool, input, result)
	if err != nil || len(published) != len(names) || published[59] != "YT/reserve alias-59" {
		t.Fatalf("wrong fallback publication: %v, %v", published, err)
	}
}

func TestYouTubeHistoryQualificationRemainsDistinctFromCurrentProbes(t *testing.T) {
	var names []string
	var nodes []autoCandidate
	history := make(map[string]bulkObservation)
	for i := range 12 {
		name := fmt.Sprint(i)
		names = append(names, name)
		nodes = append(nodes, autoCandidate{name: name})
		if i < 8 {
			history[name] = bulkObservation{Mbps: 30, PreviousMbps: 28}
		}
	}
	definition, err := definitionFor(poolcontract.BulkCapability, Options{EnhancedFilter: true})
	if err != nil {
		t.Fatal(err)
	}
	definition.Prefilter = prefilterFunc(func(context.Context, ProbeRequest) (ProbeReport, error) {
		return bulkProbeReport(capability.Result{Profile: poolcontract.BulkCapability, Probed: 2,
			ObservedQualifiedCount: 1, UnavailableCount: 1, BulkQuality: &capability.BulkQuality{}}, nodes, history), nil
	})
	result, err := runPrefilter(t.Context(), ProbeRequest{Names: names}, definition)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(result.Qualified, names[:8]) || result.Selection.Stage != StageYouTube || result.Selection.QualifiedCount != 8 ||
		result.ObservedQualifiedCount != 1 || result.RetainedCount != 7 || result.BulkQuality.Measured != 8 || result.BulkQuality.Reserves != 0 {
		t.Fatalf("history evidence or current measurements became reserve fills: %+v / %+v", result, result.Selection)
	}
	input := poolcontract.Input{}
	for _, name := range names {
		input.Proxies = append(input.Proxies, map[string]any{"name": name, "type": "http"})
	}
	pool, _ := poolcontract.Lookup(poolcontract.BulkCapability)
	_, published, err := poolcontract.ResultProviderData(pool, input, result)
	if err != nil || len(published) != 8 || published[0] != "YT/4K-stable 0" || published[7] != "YT/4K-stable 7" {
		t.Fatalf("qualified membership or measured tiers changed: %v, %v", published, err)
	}
}
