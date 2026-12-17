package poolprepare

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type cfRoundTrip func(*http.Request) (*http.Response, error)

func (f cfRoundTrip) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestCFQualification(t *testing.T) {
	script := "turnstile" + strings.Repeat(" ", 65536)
	for _, tt := range []struct {
		name          string
		status        int
		media, body   string
		recover, pass bool
	}{
		{"complete", 200, "application/javascript; charset=UTF-8", script, false, true},
		{"retry", 503, "text/html", "", true, true},
		{"bad status", 403, "text/javascript", script, false, false},
		{"html", 200, "text/html", script, false, false},
		{"stub", 200, "text/javascript", "turnstile", false, false},
		{"wrong script", 200, "text/javascript", strings.Repeat("a", 12000), false, false},
		{"too large", 200, "text/javascript", strings.Repeat("a", cfMaxBytes) + script, false, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			client := &http.Client{Timeout: cfTimeout, Transport: cfRoundTrip(func(req *http.Request) (*http.Response, error) {
				calls++
				if req.Method != "GET" || req.URL.String() != cfScript {
					t.Fatal("unexpected target")
				}
				deadline, ok := req.Context().Deadline()
				if !ok || time.Until(deadline) > 5*time.Second || cfTimeout != 5*time.Second {
					t.Fatal("missing per-attempt timeout")
				}
				code, media, body := tt.status, tt.media, tt.body
				if tt.recover && calls == 2 {
					code, media, body = 200, "text/javascript", script
				}
				return &http.Response{StatusCode: code, Header: http.Header{"Content-Type": {media}}, Body: io.NopCloser(strings.NewReader(body))}, nil
			})}
			got := checkCF(t.Context(), client)
			wantRetry := tt.recover || !tt.pass
			if got.pass != tt.pass || got.retried != wantRetry || calls != map[bool]int{false: 1, true: 2}[wantRetry] {
				t.Fatal(got, calls)
			}
		})
	}
}

func TestCFInterruptedBody(t *testing.T) {
	for _, stall := range []bool{false, true} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/javascript")
			w.Header().Set("Content-Length", "90678")
			io.WriteString(w, "turnstile"+strings.Repeat(" ", 65527))
			w.(http.Flusher).Flush()
			if stall {
				<-r.Context().Done()
			}
		}))
		client := srv.Client()
		client.Timeout = 150 * time.Millisecond
		transport := client.Transport
		client.Transport = cfRoundTrip(func(req *http.Request) (*http.Response, error) {
			local, _ := http.NewRequestWithContext(req.Context(), "GET", srv.URL, nil)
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
	order []string
}

func (f *cfFixture) Open(_ context.Context, batch []Candidate) (ProbeTransport, error) {
	for _, c := range batch {
		f.order = append(f.order, c.ID)
	}
	return f, nil
}
func (f *cfFixture) HTTPClient(c Candidate) (*http.Client, error) {
	return &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }, Transport: cfRoundTrip(func(req *http.Request) (*http.Response, error) {
		if req.URL.String() == cfScript {
			return &http.Response{StatusCode: 302, Header: http.Header{"Location": {"/turnstile/v0/g/1234/api.js"}}, Body: http.NoBody}, nil
		}
		if c.ID == "slow" {
			<-req.Context().Done()
			return nil, req.Context().Err()
		}
		code := 200
		if c.ID == "failed" {
			code = 403
		}
		return &http.Response{StatusCode: code, Header: http.Header{"Content-Type": {"application/javascript"}}, Body: io.NopCloser(strings.NewReader("turnstile" + strings.Repeat(" ", 16000)))}, nil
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

func TestCFVersionedRedirect(t *testing.T) {
	const versioned = "https://challenges.cloudflare.com/turnstile/v0/g/1234/api.js"
	for _, tt := range []struct {
		target string
		hops   int
		allow  bool
	}{
		{versioned, 1, true}, {versioned, 3, false},
		{"http://challenges.cloudflare.com/turnstile/v0/g/1234/api.js", 1, false},
		{"https://other.invalid/turnstile/v0/g/1234/api.js", 1, false},
		{"https://challenges.cloudflare.com/other/api.js", 1, false},
	} {
		req, err := http.NewRequest(http.MethodGet, tt.target, nil)
		if err != nil {
			t.Fatal(err)
		}
		if (cfRedirect(req, make([]*http.Request, tt.hops)) == nil) != tt.allow {
			t.Fatal(tt)
		}
	}
}
