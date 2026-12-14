package configrender

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"localclash/internal/poolcontract"
	"localclash/internal/rules"
	"localclash/internal/runtimeprofile"
)

func TestNewQualificationNeverReferencesLegacyProviderFiles(t *testing.T) {
	for _, pool := range poolcontract.All() {
		t.Run(pool.Capability, func(t *testing.T) {
			paths := writeRenderFixture(t)
			source, err := ReadSubscription(paths.subscription)
			if err != nil {
				t.Fatal(err)
			}
			input, err := poolcontract.FromSubscription(source)
			if err != nil {
				t.Fatal(err)
			}
			legacy := filepath.Join(paths.dir, poolcontract.Directory, input.Revision, pool.Provider+".yaml")
			if err := os.MkdirAll(filepath.Dir(legacy), 0700); err != nil {
				t.Fatal(err)
			}
			data, err := json.Marshal(map[string]any{"proxies": input.Proxies, "x-localclash-qualification-version": pool.QualificationVersion - 1})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(legacy, data, 0600); err != nil {
				t.Fatal(err)
			}
			enabled := true
			selection := rules.Selection{Version: 1, RequiredTargets: []string{"Service"}, ProxyGroups: map[string]rules.ProxyGroup{"Service": {Auto: true, PoolCapability: pool.Capability}}}
			profile := filepath.Join(paths.dir, runtimeprofile.DefaultPath)
			if _, err := runtimeprofile.Configure(profile, "", runtimeprofile.CoreSmart); err != nil {
				t.Fatal(err)
			}
			result, err := Render(Options{Source: source, RuntimeProfilePath: profile, OutputPath: filepath.Join(paths.dir, "config.yaml"), Selection: &selection, PoolsEnabled: &enabled, RulesCacheDir: paths.cacheDir, Force: true})
			if err != nil {
				t.Fatal(err)
			}
			config := readTestYAML(t, result.OutputPath)
			provider := config["proxy-providers"].(map[string]any)[pool.Provider].(map[string]any)
			path, ok := provider["path"].(string)
			if !ok || filepath.Clean(filepath.Join(paths.dir, path)) == legacy {
				t.Fatalf("old qualification became deliverable: %+v", provider)
			}
			if path != "./"+filepath.ToSlash(pool.Path(input.Revision)) {
				t.Fatalf("provider contract path: %s", path)
			}
			payload := provider["payload"].([]any)
			if len(payload) != 1 || payload[0].(map[string]any)["type"] != "reject" {
				t.Fatalf("unmeasured startup is not explicit: %+v", provider)
			}
		})
	}
}
