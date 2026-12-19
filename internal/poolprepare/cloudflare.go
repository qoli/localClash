package poolprepare

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"strings"
	"time"
)

const (
	bfmURL     = "https://204443.xyz/v1/probe"
	cfTimeout  = 5 * time.Second
	cfMaxBytes = 4096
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
	scoped := *client
	scoped.Timeout = cfTimeout
	scoped.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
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
	test, err := definitionFor(AutomaticCFID, Options{Budget: budget})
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
		var challenged bool
		r.pass, challenged = probeBFM(ctx, client)
		if r.pass || challenged {
			break
		}
	}
	return r
}

// An explicit challenge is conclusive even if a second request might succeed.
func probeBFM(ctx context.Context, client *http.Client) (passed, challenged bool) {
	var token [16]byte
	rand.Read(token[:])
	nonce := hex.EncodeToString(token[:])
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, bfmURL+"?nonce="+nonce, nil)
	if err != nil {
		return false, false
	}
	req.Header.Set("Accept", "application/json")
	req.Close = true
	resp, err := client.Do(req)
	if err != nil {
		return false, false
	}
	defer resp.Body.Close()
	if strings.EqualFold(resp.Header.Get("Cf-Mitigated"), "challenge") {
		return false, true
	}
	media, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || resp.StatusCode != http.StatusOK || media != "application/json" {
		return false, false
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, cfMaxBytes+1))
	if err != nil || len(body) > cfMaxBytes {
		return false, false
	}
	var data struct {
		Probe string `json:"probe"`
		Nonce string `json:"nonce"`
	}
	return json.Unmarshal(body, &data) == nil && data.Probe == "localclash-cf-v1" && data.Nonce == nonce, false
}
