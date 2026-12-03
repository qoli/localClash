package configrender

import (
	"path/filepath"
	"slices"
	"testing"

	"localclash/internal/poolcontract"
	"localclash/internal/rules"
	"localclash/internal/runtimeprofile"
)

func TestRenderRetiresYouTubePoolFromOlderSelection(t *testing.T) {
	paths := writeRenderFixture(t)
	selection := rules.Selection{
		Version: 1, RequiredTargets: []string{"YouTube"},
		ProxyGroups: map[string]rules.ProxyGroup{
			"Auto": {Auto: true, PoolCapability: poolcontract.RetiredAutoCapability},
			"Bulk": {Auto: true, Optional: true, PoolCapability: "youtube.sustained-download.v1"},
		},
		PolicyGroups: map[string]rules.PolicyGroup{
			"YouTube": {Manual: true, Exits: []string{"Auto", "Bulk", "DIRECT"}},
		},
	}
	for _, core := range []string{runtimeprofile.CoreMeta, runtimeprofile.CoreSmart} {
		for _, enabled := range []bool{false, true} {
			profile := filepath.Join(t.TempDir(), runtimeprofile.DefaultPath)
			if _, err := runtimeprofile.Configure(profile, "", core); err != nil {
				t.Fatal(err)
			}
			if err := runtimeprofile.SetPoolOptions(profile, enabled, true); err != nil {
				t.Fatal(err)
			}
			opts := Options{SourcePath: paths.subscription, Selection: &selection, RulesCacheDir: paths.cacheDir,
				RuntimeProfilePath: profile, OutputPath: filepath.Join(t.TempDir(), "config.yaml")}
			if _, err := Render(opts); err != nil {
				t.Fatalf("core=%s pools=%t: %v", core, enabled, err)
			}
			doc := readTestYAML(t, opts.OutputPath)
			if proxyGroupNamesFromConfig(doc)["Bulk"] || !slices.Equal(testStringSlice(proxyGroupFromConfig(t, doc, "YouTube")["proxies"]), []string{"Auto", "DIRECT"}) {
				t.Fatalf("retired pool survived rendering for core=%s pools=%t", core, enabled)
			}
		}
	}
	if selection.ProxyGroups["Bulk"].PoolCapability != "youtube.sustained-download.v1" {
		t.Fatal("render changed the persisted selection input")
	}
}
