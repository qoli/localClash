package poolprepare

import (
	"context"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
	"localclash/internal/chatgptavailable"
	"localclash/internal/poolcontract"
	"localclash/internal/proxyprobe"
)

type chatGPTProbeFunc func(context.Context, []chatgptavailable.Candidate, int) ([]chatgptavailable.Observation, error)

func (f chatGPTProbeFunc) Probe(ctx context.Context, candidates []chatgptavailable.Candidate, limit int) ([]chatgptavailable.Observation, error) {
	return f(ctx, candidates, limit)
}

func TestChatGPTStrategiesIndependentlyAdmitFirstFiftyPassingExits(t *testing.T) {
	var proxies []map[string]any
	for _, region := range []struct{ code, prefix string }{{"TW", "192.0.2"}, {"US", "198.51.100"}} {
		for i := range 60 {
			proxies = append(proxies, map[string]any{"name": fmt.Sprintf("%s-%02d", region.code, i), "type": "ss", "server": fmt.Sprintf("%s.%d", region.prefix, i+1)})
		}
	}
	proxies = append(proxies, map[string]any{"name": "US-alias", "type": "ss", "server": "198.51.100.8"},
		map[string]any{"name": "unknown", "type": "ss", "server": "server.invalid"})
	input, err := poolcontract.NewInput(proxies)
	if err != nil {
		t.Fatal(err)
	}
	names, err := proxyprobe.SelectableNames(proxies)
	if err != nil {
		t.Fatal(err)
	}
	var data []byte
	for code, cidr := range map[string]string{"US": "198.51.100.0/24", "TW": "192.0.2.0/24"} {
		prefix := netip.MustParsePrefix(cidr)
		address := protowire.AppendBytes(protowire.AppendTag(nil, 1, protowire.BytesType), prefix.Addr().AsSlice())
		address = protowire.AppendVarint(protowire.AppendTag(address, 2, protowire.VarintType), uint64(prefix.Bits()))
		entry := protowire.AppendString(protowire.AppendTag(nil, 1, protowire.BytesType), code)
		entry = protowire.AppendBytes(protowire.AppendTag(entry, 2, protowire.BytesType), address)
		data = protowire.AppendBytes(protowire.AppendTag(data, 1, protowire.BytesType), entry)
	}
	dir := t.TempDir()
	geoPath := filepath.Join(dir, "geoip.dat")
	if err := os.WriteFile(geoPath, data, 0600); err != nil {
		t.Fatal(err)
	}
	union := make(map[string]bool)
	for _, tc := range []struct {
		id, region string
		failures   int
	}{
		{poolcontract.ChatGPTUSCapability, "US", 7}, {poolcontract.ChatGPTTWCapability, "TW", 2},
	} {
		t.Run(tc.region, func(t *testing.T) {
			definition, err := definitionFor(tc.id, Options{})
			if err != nil {
				t.Fatal(err)
			}
			adapter := definition.Prefilter.(chatGPTPrefilter)
			probe := chatGPTProbeFunc(func(_ context.Context, candidates []chatgptavailable.Candidate, limit int) ([]chatgptavailable.Observation, error) {
				if limit != 50 || len(candidates) != 121 || candidates[0].Name != tc.region+"-00" {
					t.Fatalf("strategy did not order the complete distinct universe: target=%d candidates=%d first=%s", limit, len(candidates), candidates[0].Name)
				}
				var observations []chatgptavailable.Observation
				// Include successful in-flight checks after convergence. Final
				// selection must still retain the first 50 in strategy order.
				for i, candidate := range candidates[:tc.failures+52] {
					observations = append(observations, chatgptavailable.Observation{Fingerprint: candidate.Fingerprint,
						Available: i >= tc.failures, StatsigCountry: "JP"})
				}
				return observations, nil
			})
			definition.Prefilter = prefilterFunc(func(ctx context.Context, request ProbeRequest) (ProbeReport, error) {
				result, err := chatgptavailable.RebuildSelected(ctx, input.Proxies, request.Names, probe, chatgptavailable.Options{
					SnapshotPath: filepath.Join(dir, tc.region+".json"), QualifiedLimit: request.Policy.QualifiedLimit,
					GeoIPPath: geoPath, CountryOrder: poolcontract.ChatGPTCountryOrder(adapter.capability)})
				result.Profile = adapter.capability
				return ProbeReport{Stages: []ProbeStage{{ID: StageChatGPT, Qualified: result.Qualified, Measurements: result}}}, err
			})
			result, err := runPrefilter(t.Context(), ProbeRequest{Input: input, Names: names}, definition)
			if err != nil {
				t.Fatal(err)
			}
			var want []string
			for i := tc.failures; i < tc.failures+50; i++ {
				want = append(want, fmt.Sprintf("%s-%02d", tc.region, i))
			}
			if result.Profile != tc.id || !slices.Equal(result.Qualified, want) || result.Selection.SelectedCount != 50 || result.Selection.Stage != StageChatGPT {
				t.Fatalf("wrong independent admission: %+v / %+v", result, result.Selection)
			}
			if result.GeoIPOrder.PredictedCounts["US"] != 60 || result.GeoIPOrder.PredictedCounts["TW"] != 60 || result.GeoIPOrder.PredictedCounts["unknown"] != 1 {
				t.Fatalf("wrong complete-universe ordering evidence: %+v", result.GeoIPOrder)
			}
			pool, _ := poolcontract.Lookup(tc.id)
			_, published, err := poolcontract.ResultProviderData(pool, input, result)
			if err != nil || !slices.Equal(published, want) {
				t.Fatalf("provider lost strategy membership: %v, %v", published, err)
			}
			for _, name := range result.Qualified {
				union[name] = true
				if result.StatsigCountries[name] != "JP" {
					t.Fatal("GeoIP prediction overwrote the measured Statsig country")
				}
			}
		})
	}
	if len(union) != 100 {
		t.Fatalf("strategies still share a global fifty-member cap: %d", len(union))
	}
}
