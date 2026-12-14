package configrender

import (
	"path/filepath"
	"slices"
	"testing"

	"localclash/internal/poolcontract"
	"localclash/internal/rules"
	"localclash/internal/runtimeprofile"
	"localclash/internal/smartpolicy"
)

func TestChatGPTCountryStrategiesRenderIndependentProvidersForStoredAndNewIntent(t *testing.T) {
	for _, legacy := range []bool{true, false} {
		for _, core := range []string{runtimeprofile.CoreMeta, runtimeprofile.CoreSmart} {
			paths := writeRenderFixture(t)
			profile := filepath.Join(paths.dir, runtimeprofile.DefaultPath)
			if _, err := runtimeprofile.Configure(profile, "", core); err != nil {
				t.Fatal(err)
			}
			usID, twID := poolcontract.ChatGPTUSCapability, poolcontract.ChatGPTTWCapability
			if legacy {
				usID, twID = poolcontract.ChatGPTCapability, poolcontract.ChatGPTCapability
			}
			selection := rules.Selection{Version: 1, RequiredTargets: []string{"renamed-US", "renamed-TW"}, ProxyGroups: map[string]rules.ProxyGroup{
				"renamed-US": {Auto: true, PoolCapability: usID, SmartPriority: []smartpolicy.Rule{{Label: "US", Pattern: "US", Factor: 5}}},
				"renamed-TW": {Auto: true, PoolCapability: twID, SmartPriority: []smartpolicy.Rule{{Label: "TW", Pattern: "TW", Factor: 5}}},
			}}
			enabled := true
			opts := Options{SourcePath: paths.subscription, RuntimeProfilePath: profile, OutputPath: filepath.Join(paths.dir, "out.yaml"),
				Selection: &selection, RulesCacheDir: paths.cacheDir, PoolsEnabled: &enabled, Force: true}
			if _, err := Render(opts); err != nil {
				t.Fatal(err)
			}
			doc := readTestYAML(t, opts.OutputPath)
			if core == runtimeprofile.CoreMeta {
				if doc["proxy-providers"] != nil || doc[poolcontract.RevisionKey] != nil {
					t.Fatal("Meta acquired a qualified provider")
				}
				for _, name := range []string{"renamed-US", "renamed-TW"} {
					group := proxyGroupFromConfig(t, doc, name)
					if group["type"] != "url-test" || group["use"] != nil || len(testStringSlice(group["proxies"])) == 0 {
						t.Fatalf("unexpected Meta group: %v", group)
					}
				}
				continue
			}
			providers := doc["proxy-providers"].(map[string]any)
			if len(providers) != 2 || providers["localclash-qualified-chatgpt"] != nil {
				t.Fatalf("legacy=%t core=%s: strategies still share their provider: %v", legacy, core, providers)
			}
			for group, id := range map[string]string{"renamed-US": poolcontract.ChatGPTUSCapability, "renamed-TW": poolcontract.ChatGPTTWCapability} {
				pool, _ := poolcontract.Lookup(id)
				use := testStringSlice(proxyGroupFromConfig(t, doc, group)["use"])
				if !slices.Equal(use, []string{pool.Provider}) {
					t.Fatalf("legacy=%t core=%s group=%s uses %v", legacy, core, group, use)
				}
				provider := providers[pool.Provider].(map[string]any)
				if (provider["override"] != nil) != (core == runtimeprofile.CoreSmart) {
					t.Fatalf("wrong country metadata adapter for %s: %v", core, provider)
				}
			}
		}
	}
}
