package poolprepare

import (
	"context"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type cfRoundTrip func(*http.Request) (*http.Response, error)

func (f cfRoundTrip) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func bfmBody(req *http.Request) string {
	return `{"probe":"localclash-cf-v1","nonce":"` + req.URL.Query().Get("nonce") + `","colo":"HKG"}`
}

func TestCFQualification(t *testing.T) {
	for _, tt := range []struct {
		name        string
		status      int
		media, body string
		pass        bool
		calls       int
	}{
		{"complete", 200, "application/json; charset=utf-8", "valid", true, 1},
		{"retry", 503, "text/html", "", true, 2},
		{"challenge", 403, "text/html", "", false, 1},
		{"challenge on success", 200, "application/json", "valid", false, 1},
		{"bad status", 403, "application/json", "valid", false, 2},
		{"html", 200, "text/html", "valid", false, 2},
		{"wrong nonce", 200, "application/json", `{"probe":"localclash-cf-v1","nonce":"old"}`, false, 2},
		{"wrong probe", 200, "application/json", "wrong", false, 2},
		{"trailing data", 200, "application/json", "extra", false, 2},
		{"oversized", 200, "application/json", "large", false, 2},
		{"redirect", 302, "application/json", "valid", false, 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			previous := ""
			client := &http.Client{Timeout: cfTimeout, Transport: cfRoundTrip(func(req *http.Request) (*http.Response, error) {
				calls++
				nonce := req.URL.Query().Get("nonce")
				raw, err := hex.DecodeString(nonce)
				if err != nil || len(raw) != 16 || nonce == previous || req.Method != "GET" || req.URL.String() != "https://204443.xyz/v1/probe?nonce="+nonce || req.Header.Get("Accept") != "application/json" {
					t.Fatal("unexpected request")
				}
				previous = nonce
				deadline, ok := req.Context().Deadline()
				if !ok || time.Until(deadline) > 5*time.Second || cfTimeout != 5*time.Second {
					t.Fatal("missing deadline")
				}
				code, media, body := tt.status, tt.media, tt.body
				if tt.name == "retry" && calls == 2 {
					code, media, body = 200, "application/json", "valid"
				}
				h := http.Header{"Content-Type": {media}}
				if strings.HasPrefix(tt.name, "challenge") {
					h.Set("CF-Mitigated", "challenge")
				}
				if code == 302 {
					h.Set("Location", "https://example.invalid/")
				}
				switch body {
				case "valid":
					body = bfmBody(req)
				case "wrong":
					body = strings.Replace(bfmBody(req), "localclash-cf-v1", "other", 1)
				case "extra":
					body = bfmBody(req) + "{}"
				case "large":
					body = bfmBody(req) + strings.Repeat(" ", cfMaxBytes)
				}
				return &http.Response{StatusCode: code, Header: h, Body: io.NopCloser(strings.NewReader(body))}, nil
			})}
			got, err := (cfTest{}).Probe(t.Context(), Candidate{}, &cfFixture{client: client})
			if err != nil || (got.Verdict == Passed) != tt.pass || calls != tt.calls || (got.Attributes["retried"] == "true") != (tt.calls == 2) {
				t.Fatal(got, err, calls)
			}
		})
	}
}

func TestCFInterruptedBody(t *testing.T) {
	for _, stall := range []bool{false, true} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Length", "90678")
			io.WriteString(w, bfmBody(r))
			w.(http.Flusher).Flush()
			if stall {
				<-r.Context().Done()
			}
		}))
		client := srv.Client()
		client.Timeout = 150 * time.Millisecond
		transport := client.Transport
		client.Transport = cfRoundTrip(func(req *http.Request) (*http.Response, error) {
			local, _ := http.NewRequestWithContext(req.Context(), "GET", srv.URL+"?"+req.URL.RawQuery, nil)
			return transport.RoundTrip(local)
		})
		got := checkCF(t.Context(), client)
		srv.Close()
		if got.pass || !got.retried {
			t.Fatal(stall, got)
		}
	}
}

type cfFixture struct {
	inertTransport
	order  []string
	client *http.Client
}

func (f *cfFixture) Open(_ context.Context, batch []Candidate) (ProbeTransport, error) {
	for _, c := range batch {
		f.order = append(f.order, c.ID)
	}
	return f, nil
}
func (f *cfFixture) HTTPClient(c Candidate) (*http.Client, error) {
	if f.client != nil {
		return f.client, nil
	}
	return &http.Client{Transport: cfRoundTrip(func(req *http.Request) (*http.Response, error) {
		if c.ID == "slow" {
			<-req.Context().Done()
			return nil, req.Context().Err()
		}
		code := 200
		if c.ID == "failed" {
			code = 403
		}
		return &http.Response{StatusCode: code, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(bfmBody(req)))}, nil
	})}, nil
}

func TestCFHistoryOrder(t *testing.T) {
	f := &cfFixture{}
	exits := []AutomaticExit{{ID: "new"}, {ID: "failed", DeliveryScore: 8}, {ID: "good", DeliveryScore: 1}, {ID: "passed"}, {ID: "best", DeliveryScore: 2}}
	records := map[string]HistoryRecord{"passed": {Verdict: Passed}, "failed": {Verdict: Failed}}
	r, err := RunAutomaticCF(t.Context(), exits, records, Budget{}, f)
	if err != nil || strings.Join(f.order, ",") != "passed,best,good,new,failed" || r.HistoryPassed != 1 || r.Usage.Completed != 5 || len(r.Qualified) != 4 {
		t.Fatal(f.order, err, r.Usage)
	}
	for _, v := range r.Results {
		if v.ID == "failed" && (v.Verdict != Failed || v.Attributes["retried"] != "true") {
			t.Fatal(v)
		}
	}
}
func TestCFBudgetDoesNotBlacklist(t *testing.T) {
	r, err := RunAutomaticCF(t.Context(), []AutomaticExit{{ID: "slow"}}, nil, Budget{Duration: 100 * time.Millisecond}, &cfFixture{})
	if err != nil || r.Usage.Cancelled != 1 || r.Usage.Completed != 0 || len(r.History.Records) != 0 {
		t.Fatal(err, r.Usage)
	}
}
