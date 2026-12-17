package poolprepare

import (
	"bytes"
	"context"
	"io"
	"mime"
	"net/http"
	"strings"
	"time"
)

const (
	cfScript   = "https://challenges.cloudflare.com/turnstile/v0/api.js"
	cfTimeout  = 5 * time.Second
	cfMaxBytes = 1 << 20
)

type cfResult struct {
	pass, retried bool
}

type cfTest struct{ definition TestDefinition }

func (t cfTest) Definition() TestDefinition { return t.definition }
func (t cfTest) Order(_ context.Context, c []Candidate) ([]Candidate, error) {
	return OrderByEvidence(c), nil
}
func (t cfTest) Probe(ctx context.Context, c Candidate, transport ProbeTransport) (ProbeResult, error) {
	client, err := transport.HTTPClient(c)
	if err != nil {
		return ProbeResult{}, err
	}
	// Override redirect handling only for this fixed resource. Client.Timeout
	// covers the whole chain including the body of the versioned script.
	scoped := *client
	scoped.Timeout = cfTimeout
	scoped.CheckRedirect = cfRedirect
	result := checkCF(ctx, &scoped)
	observation := ProbeResult{Verdict: Failed}
	if result.pass {
		observation.Verdict = Passed
	}
	if result.retried {
		observation.Attributes = map[string]string{"retried": "true"}
	}
	return observation, nil
}

// RunAutomaticCF uses the already validated Smart snapshot. History is keyed by
// endpoint, including when a new display name represents the same exit.
func RunAutomaticCF(ctx context.Context, exits []AutomaticExit, records map[string]HistoryRecord, budget Budget, transport TransportFactory) (RunResult, error) {
	test, err := definitionFor(automaticCFID, Options{Budget: budget})
	if err != nil {
		return RunResult{}, err
	}
	d := test.Definition()
	source := &Source{spec: d.Source, byID: make(map[string]int)}
	for _, exit := range exits {
		c := Candidate{ID: exit.ID, Name: exit.Name, Names: []string{exit.Name}}
		if exit.DeliveryScore > 0 {
			c.Hints.Weight = &exit.DeliveryScore
		}
		source.byID[c.ID] = len(source.candidates)
		source.candidates = append(source.candidates, c)
	}
	previous := HistorySnapshot{ProtocolVersion: ProtocolVersion, TestID: d.ID, TestVersion: d.Version, Records: records}
	return Run(ctx, test, source, transport, previous, 4)
}

func checkCF(ctx context.Context, client *http.Client) cfResult {
	var r cfResult
	for attempt := 0; attempt < 2 && ctx.Err() == nil; attempt++ {
		r.retried = attempt > 0
		if downloadCF(ctx, client) {
			r.pass = true
			return r
		}
	}
	return r
}

func cfRedirect(req *http.Request, via []*http.Request) error {
	u := req.URL
	if len(via) > 2 || u.Scheme != "https" || u.Host != "challenges.cloudflare.com" || u.User != nil ||
		!strings.HasPrefix(u.Path, "/turnstile/v0/") || !strings.HasSuffix(u.Path, "/api.js") {
		return http.ErrUseLastResponse
	}
	return nil
}

func downloadCF(ctx context.Context, client *http.Client) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, cfScript, nil)
	if err != nil {
		return false
	}
	req.Close = true // Retry on a new connection through the same exit.
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	media, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || resp.StatusCode != http.StatusOK || (media != "application/javascript" && media != "text/javascript") {
		return false
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, cfMaxBytes+1))
	return err == nil && len(body) > 10000 && len(body) <= cfMaxBytes && bytes.Contains(body, []byte("turnstile"))
}
