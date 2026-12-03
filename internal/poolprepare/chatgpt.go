package poolprepare

import (
	"context"
	"encoding/json"
	"path/filepath"

	"localclash/internal/capability"
	"localclash/internal/chatgptavailable"
	"localclash/internal/poolcontract"
)

type chatGPTTest struct {
	definition TestDefinition
	prober     *chatgptavailable.MihomoProber
	geoPath    string
	countries  []string
	geoOrder   *capability.GeoIPOrder
	enhanced   bool
}

func (test *chatGPTTest) Definition() TestDefinition { return test.definition }
func (test *chatGPTTest) Order(ctx context.Context, candidates []Candidate) ([]Candidate, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(test.countries) > 0 && len(candidates) > 0 {
		values := make([]chatgptavailable.Candidate, len(candidates))
		byID := make(map[string]Candidate, len(candidates))
		for i, c := range candidates {
			values[i] = chatgptavailable.Candidate{Name: c.Name, Fingerprint: c.ID, Proxy: c.Definition}
			byID[c.ID] = c
		}
		report, err := chatgptavailable.OrderCandidates(values, test.geoPath, test.countries)
		if err != nil {
			return nil, err
		}
		if test.geoOrder == nil {
			test.geoOrder = report
		} else {
			for country, count := range report.PredictedCounts {
				test.geoOrder.PredictedCounts[country] += count
			}
			for country, count := range report.NameHintCounts {
				test.geoOrder.NameHintCounts[country] += count
			}
		}
		for i, value := range values {
			candidates[i] = byID[value.Fingerprint]
		}
	}
	return OrderByEvidence(candidates), nil
}
func (test *chatGPTTest) Probe(ctx context.Context, candidate Candidate, transport ProbeTransport) (ProbeResult, error) {
	client, err := transport.HTTPClient(candidate)
	if err != nil {
		return ProbeResult{}, err
	}
	defer client.CloseIdleConnections()
	observation := test.prober.ProbeExit(ctx, chatgptavailable.Candidate{Name: candidate.Name, Fingerprint: candidate.ID, Proxy: candidate.Definition}, client)
	evidence, err := json.Marshal(observation)
	if err != nil {
		return ProbeResult{}, err
	}
	result := ProbeResult{Verdict: Failed, Evidence: evidence, Attributes: map[string]string{"country": observation.StatsigCountry}}
	if observation.Available {
		result.Verdict = Passed
	}
	return result, nil
}
func (test *chatGPTTest) annotate(result *capability.Result, run RunResult) {
	var observations []chatgptavailable.Observation
	for _, outcome := range run.Results {
		var observation chatgptavailable.Observation
		if len(outcome.Evidence) > 0 && json.Unmarshal(outcome.Evidence, &observation) == nil {
			observations = append(observations, observation)
		}
	}
	result.GeoIPOrder = test.geoOrder
	result.ChatGPTStreaming = chatgptavailable.StreamingSummary(observations, test.enhanced)
}
func newChatGPTTest(definition TestDefinition, opts Options) (CommunicationTest, error) {
	prober, err := chatgptavailable.NewMihomoProber(chatgptavailable.MihomoOptions{
		EnhancedFilter: opts.EnhancedFilter,
	})
	if err != nil {
		return nil, err
	}
	return &chatGPTTest{definition: definition, prober: prober, enhanced: opts.EnhancedFilter,
		geoPath: filepath.Join(opts.RuntimeDir, "geoip.dat"), countries: poolcontract.ChatGPTCountryOrder(definition.ID)}, nil
}
