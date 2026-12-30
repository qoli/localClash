package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"localclash/internal/configpatch"
	"localclash/internal/customsites"
	"localclash/internal/localconfig"
	"localclash/internal/policytemplate"
	"localclash/internal/runtimeprofile"
)

func TestRunProductMigratesLegacyTemplateAndKeepsViuTVChoice(t *testing.T) {
	templates, err := filepath.Abs(policytemplate.DefaultDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"fresh", "reapply_pre_viutv", "sync_pre_viutv", "sync_shared_smart_viutv", "sync_dedicated_viutv", "sync_split_rules_viutv"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("LOCALCLASH_WORKDIR", dir)
			t.Chdir(dir)
			writeMainExecutableCore(t, filepath.Join(dir, runtimeprofile.MetaCorePath), "Mihomo template fixture")
			templatesDir := filepath.Join(dir, policytemplate.DefaultDir)
			if err := os.CopyFS(templatesDir, os.DirFS(templates)); err != nil {
				t.Fatal(err)
			}
			manifestPath := filepath.Join(templatesDir, "localclash-default.json")
			currentManifest, err := os.ReadFile(manifestPath)
			if err != nil {
				t.Fatal(err)
			}
			input := filepath.Join(dir, "template-input.json")
			apply := func(refresh bool) {
				t.Helper()
				request := configInput{
					Version: 1, Template: policytemplate.TemplateLocalClashDefault,
					RuntimeProfile: "router", Core: "meta", RefreshPolicyTemplatePatches: refresh,
				}
				data, err := json.Marshal(request)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(input, data, 0o600); err != nil {
					t.Fatal(err)
				}
				output, err := captureStdoutAllowError(t, func() error {
					return run([]string{"config", "apply-template", "--input", input, "--json"})
				})
				if err != nil {
					t.Fatalf("formal template apply failed: %v; response=%s", err, output)
				}
				var result struct {
					OK bool `json:"ok"`
				}
				if err := json.Unmarshal([]byte(output), &result); err != nil || !result.OK {
					t.Fatalf("formal template response=%s decode error=%v", output, err)
				}
			}
			registryDir := filepath.Join(dir, configpatch.RegistryDirName)
			if mode != "fresh" {
				// Simulate old installations before and after the dedicated ViuTV
				// patch. All 13 historic IDs must be retired in a single import.
				manifest := policytemplate.File{ID: policytemplate.TemplateLocalClashDefault, Name: "Legacy"}
				hasViu := strings.HasSuffix(mode, "_smart_viutv") || mode == "sync_dedicated_viutv" || mode == "sync_split_rules_viutv"
				for _, name := range []string{"region-exits", "direct-baseline", "quic-main", "communication-social", "ai-dev-speedtest", "steam", "platform-media", "viutv", "games", "syncnext-app-maintenance", "binance", "cloudflare-geoip", "tail-fallback"} {
					if name == "viutv" && !hasViu {
						continue
					}
					ref := policytemplate.PatchRef{ID: "default." + name + ".v1", Path: "legacy/" + name + ".json"}
					manifest.Patches = append(manifest.Patches, ref)
					patch := policytemplate.PatchFile{ID: ref.ID, Description: name}
					if name == "region-exits" {
						patch.Config.PolicyGroups = map[string]localconfig.PolicyGroup{"🌐 全球直连": {Mode: "manual", Exits: []string{"DIRECT"}}}
					}
					if name == "viutv" {
						patch.Config.PolicyGroups = map[string]localconfig.PolicyGroup{}
						patch.Config.CustomRules = []localconfig.CustomRule{{ID: "viutv-playback-hosts", Target: "📺 ViuTV"}}
						group := localconfig.PolicyGroup{Mode: "manual"}
						group.Exits = []string{"🇭🇰 香港节点", "REJECT"}
						if mode == "sync_split_rules_viutv" {
							group.Exits = []string{"🇭🇰 香港节点", "DIRECT"}
						}
						if mode == "sync_dedicated_viutv" {
							patch.Config.ProxyGroups = map[string]localconfig.ProxyGroup{
								"🇭🇰 ViuTV 香港节点": {
									Mode: "manual", Optional: true,
									Match: &localconfig.Match{Type: "name_regex", Pattern: "(香港|HK|Hong.?Kong)"},
								},
							}
							group.Exits = []string{"🇭🇰 ViuTV 香港节点", "REJECT"}
						}
						patch.Config.PolicyGroups["📺 ViuTV"] = group
						for i := range patch.Config.CustomRules {
							var oldRules []localconfig.CustomRuleLine
							for _, rule := range []localconfig.CustomRuleLine{
								{Type: "domain_suffix", Value: "viu.tv"},
								{Type: "domain", Value: "api.viu.now.com"},
								{Type: "domain", Value: "cdn01r.now.com"},
								{Type: "domain", Value: "cdn01.now.com"},
								{Type: "domain", Value: "fwp.nowe.com"},
							} {
								if mode != "sync_shared_smart_viutv" || rule.Value != "cdn01.now.com" {
									oldRules = append(oldRules, rule)
								}
							}
							patch.Config.CustomRules[i].Rules = oldRules
						}
					}
					data, err := json.Marshal(patch)
					if err != nil {
						t.Fatal(err)
					}
					writeMainTestFile(t, filepath.Join(templatesDir, ref.Path), string(data))
				}
				data, err := json.Marshal(manifest)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(manifestPath, data, 0o600); err != nil {
					t.Fatal(err)
				}
				apply(false)
				before, err := configpatch.Load(registryDir)
				if err != nil {
					t.Fatal(err)
				}
				if _, exists := before.ByID["default.viutv.v1"]; exists != hasViu || len(before.Records) != len(manifest.Patches) {
					t.Fatal("synthetic prior registry was not established")
				}
				if err := os.WriteFile(manifestPath, currentManifest, 0600); err != nil {
					t.Fatal(err)
				}
			}
			if mode != "fresh" {
				if err := policytemplate.SaveChoices(dir, policytemplate.Choices{"viutv": true, "ai": false}); err != nil {
					t.Fatal(err)
				}
			}
			sites := customsites.DefaultPaths(dir)
			pair := customsites.EmptyState()
			for route, pattern := range map[string]string{customsites.RouteDirect: "keep.example.invalid", customsites.RouteProxy: "proxy.example.invalid", customsites.RouteReject: "reject.example.invalid"} {
				pair, _, err = customsites.Add(pair, route, pattern, time.Unix(1, 0).UTC())
				if err != nil {
					t.Fatal(err)
				}
			}
			if err := os.MkdirAll(filepath.Dir(sites.Proxy), 0o700); err != nil {
				t.Fatal(err)
			}
			beforeSiteFiles := map[string][]byte{}
			for path, doc := range map[string]customsites.Document{sites.Proxy: pair.Proxy, sites.Direct: pair.Direct, sites.Reject: pair.Reject} {
				data, err := customsites.MarshalDocument(doc)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, data, 0o600); err != nil {
					t.Fatal(err)
				}
				beforeSiteFiles[path] = data
			}
			beforeSites, err := customsites.SnapshotChecked(pair)
			if err != nil {
				t.Fatal(err)
			}
			apply(mode == "sync_pre_viutv" || mode == "sync_shared_smart_viutv" || mode == "sync_dedicated_viutv" || mode == "sync_split_rules_viutv")
			registry, err := configpatch.Load(registryDir)
			if err != nil {
				t.Fatal(err)
			}
			if len(registry.Records) != 1 || registry.Records[0].Patch.PatchID != "default.localclash-default.v1" || registry.Records[0].Patch.Status != configpatch.StatusEnabled {
				t.Fatal("legacy template patches were not replaced by one managed snapshot")
			}
			intent, err := localconfig.Load(filepath.Join(dir, "localclash-intent.json"))
			if err != nil {
				t.Fatal(err)
			}
			if _, exists := intent.ProxyGroups["🇭🇰 ViuTV 香港节点"]; exists {
				t.Fatal("compiled intent retained the dedicated ViuTV Hong Kong selector")
			}
			wantTarget := "🎞 媒体"
			if _, ok := intent.PolicyGroups["🌐 全球直连"]; ok {
				t.Fatal("retired selector survived upgrade")
			}
			if mode != "fresh" {
				wantTarget = "📺 ViuTV"
				if _, ok := intent.PolicyGroups["🧠 AI"]; ok {
					t.Fatal("explicit group removal lost on update")
				}
				if got := intent.PolicyGroups["📺 ViuTV"].Exits; !reflect.DeepEqual(got, []string{"🇭🇰 香港节点", "🎯 手动选择", "DIRECT"}) {
					t.Fatalf("compiled ViuTV exits = %+v", got)
				}
			} else if _, ok := intent.PolicyGroups["📺 ViuTV"]; ok {
				t.Fatal("fresh install enabled optional ViuTV")
			}
			viuIndex, cloudflareIndex := -1, -1
			for index, rule := range intent.CustomRules {
				if rule.ID == "viutv-playback-hosts" {
					viuIndex = index
					if rule.Target != wantTarget || len(rule.Rules) != 1 || rule.Rules[0].Type != "domain_regex" {
						t.Fatalf("compiled ViuTV coverage = %+v", rule)
					}
				}
				if rule.ID == "cloudflare-geoip" {
					cloudflareIndex = index
				}
			}
			if viuIndex < 0 || cloudflareIndex <= viuIndex || intent.Generated == nil || intent.Generated.RegistryHash != registry.Hash(policytemplate.TemplateLocalClashDefault) {
				t.Fatalf("compiled intent ordering/provenance invalid: ViuTV=%d Cloudflare=%d generated=%+v", viuIndex, cloudflareIndex, intent.Generated)
			}
			afterPair, err := customsites.Load(sites)
			if err != nil {
				t.Fatal(err)
			}
			afterSites, err := customsites.SnapshotChecked(afterPair)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(beforeSites, afterSites) {
				t.Fatalf("template import changed custom-site state: before=%+v after=%+v", beforeSites, afterSites)
			}
			for path, before := range beforeSiteFiles {
				after, err := os.ReadFile(path)
				if err != nil || !reflect.DeepEqual(before, after) {
					t.Fatalf("template import changed custom-site file %s: %v", path, err)
				}
			}
		})
	}
}
