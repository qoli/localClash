package poolprepare

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
	"localclash/internal/chatgptavailable"
	"localclash/internal/poolcontract"
	"localclash/internal/proxyprobe"
)

func TestChatGPTStrategiesIncludePreferredHostnameAndRelayedExitsBeforeFilling(t *testing.T) {
	for _, serverKind := range []string{"hostname", "US relay IP"} {
		t.Run(serverKind, func(t *testing.T) {
			// All exits pass. Taiwan's server is either a hostname or an entry
			// address in the US; neither identifies its actual egress country.
			var proxies []map[string]any
			for i := range 60 {
				proxies = append(proxies, map[string]any{"name": fmt.Sprintf("US-%02d", i), "type": "ss", "server": fmt.Sprintf("192.0.2.%d", i+1)})
			}
			for i := range 2 {
				server := fmt.Sprintf("taiwan-%d.invalid", i)
				if serverKind == "US relay IP" {
					server = fmt.Sprintf("192.0.2.%d", i+100)
				}
				proxies = append(proxies, map[string]any{"name": fmt.Sprintf("[02] 🇹🇼 台湾%02d", i+1), "type": "ss", "server": server})
			}
			input, err := poolcontract.NewInput(proxies)
			if err != nil {
				t.Fatal(err)
			}
			names, err := proxyprobe.SelectableNames(proxies)
			if err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			geoPath := filepath.Join(dir, "geoip.dat")
			cidr := protowire.AppendBytes(protowire.AppendTag(nil, 1, protowire.BytesType), []byte{192, 0, 2, 0})
			cidr = protowire.AppendVarint(protowire.AppendTag(cidr, 2, protowire.VarintType), 24)
			entry := protowire.AppendString(protowire.AppendTag(nil, 1, protowire.BytesType), "US")
			entry = protowire.AppendBytes(protowire.AppendTag(entry, 2, protowire.BytesType), cidr)
			if err := os.WriteFile(geoPath, protowire.AppendBytes(protowire.AppendTag(nil, 1, protowire.BytesType), entry), 0600); err != nil {
				t.Fatal(err)
			}
			for _, id := range []string{poolcontract.ChatGPTUSCapability, poolcontract.ChatGPTTWCapability} {
				t.Run(id, func(t *testing.T) {
					definition, err := definitionFor(id, Options{})
					if err != nil {
						t.Fatal(err)
					}
					probe := chatGPTProbeFunc(func(_ context.Context, candidates []chatgptavailable.Candidate, limit int) ([]chatgptavailable.Observation, error) {
						var observations []chatgptavailable.Observation
						for _, candidate := range candidates[:limit] {
							country := "US"
							if strings.Contains(candidate.Name, "台湾") {
								country = "TW"
							}
							observations = append(observations, chatgptavailable.Observation{Fingerprint: candidate.Fingerprint, Available: true, StatsigCountry: country})
						}
						return observations, nil
					})
					definition.Prefilter = prefilterFunc(func(ctx context.Context, request ProbeRequest) (ProbeReport, error) {
						result, err := chatgptavailable.RebuildSelected(ctx, input.Proxies, request.Names, probe, chatgptavailable.Options{
							SnapshotPath: filepath.Join(dir, id+".json"), QualifiedLimit: request.Policy.QualifiedLimit,
							GeoIPPath: geoPath, CountryOrder: poolcontract.ChatGPTCountryOrder(id)})
						result.Profile = id
						return ProbeReport{Stages: []ProbeStage{{ID: StageChatGPT, Qualified: result.Qualified, Measurements: result}}}, err
					})
					result, err := runPrefilter(t.Context(), ProbeRequest{Input: input, Names: names}, definition)
					if err != nil {
						t.Fatal(err)
					}
					want := slices.Clone(names[:50])
					if id == poolcontract.ChatGPTTWCapability {
						want = append(slices.Clone(names[60:]), names[:48]...)
					}
					if !slices.Equal(result.Qualified, want) || result.Probed != 50 || result.UnprobedCount != 12 {
						t.Fatalf("preferred exits were skipped before the pool filled: members=%v probed=%d unprobed=%d", result.Qualified, result.Probed, result.UnprobedCount)
					}
					if result.GeoIPOrder.NameHintCounts["TW"] != 2 || result.GeoIPOrder.NameHintCounts["US"] != 60 {
						t.Fatalf("name-ordering evidence lost the hostname/relay hints: %+v", result.GeoIPOrder)
					}
					pool, _ := poolcontract.Lookup(id)
					_, published, err := poolcontract.ResultProviderData(pool, input, result)
					if err != nil || len(published) != 50 {
						t.Fatalf("publish region membership: %v, %v", published, err)
					}
					if id == poolcontract.ChatGPTTWCapability && (!slices.Contains(published, names[60]) || !slices.Contains(published, names[61])) {
						t.Fatalf("Taiwan provider lost its measured Taiwan exits: %v", published)
					}
					for _, name := range names[60:] {
						if id == poolcontract.ChatGPTTWCapability && result.StatsigCountries[name] != "TW" {
							t.Fatalf("Taiwan membership has no measured country: %s", name)
						}
					}
				})
			}
		})
	}
}
