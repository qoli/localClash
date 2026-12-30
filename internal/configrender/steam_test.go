package configrender

import (
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"localclash/internal/localconfig"
	"localclash/internal/policytemplate"
	"localclash/internal/rules"
	"localclash/internal/runtimeprofile"
)

func TestRenderSteamBroadcastBeforeSharedDownloadsAndStore(t *testing.T) {
	for _, core := range []string{runtimeprofile.CoreMeta, runtimeprofile.CoreSmart} {
		t.Run(core, func(t *testing.T) {
			config, _, err := policytemplate.BuildWithChoices(filepath.Join("..", "..", policytemplate.DefaultDir), policytemplate.TemplateLocalClashDefault, policytemplate.Choices{"steam": true, "steam-broadcast": true})
			if err != nil {
				t.Fatal(err)
			}
			// Exercise the real template and renderer without fetching unrelated packs.
			var selected []localconfig.Pack
			var cached []rules.Pack
			for _, pack := range config.Packs {
				if pack.Source == "v2fly-dlc" && (pack.Pack == "category-game-platforms-download" || pack.Pack == "steam") {
					selected = append(selected, pack)
					cached = append(cached, rules.Pack{ID: pack.Pack, Renderable: true, Components: []rules.Component{{ID: "domain", Behavior: "v2fly-dlc"}}})
				}
			}
			config.Packs = selected
			paths := writeRenderFixture(t)
			profile := filepath.Join(paths.dir, runtimeprofile.DefaultPath)
			if _, err := runtimeprofile.Configure(profile, "", core); err != nil {
				t.Fatal(err)
			}
			if err := rules.WritePackIndex(rules.PackIndexPath(paths.cacheDir), map[string]rules.PackCache{
				"v2fly-dlc": {Version: 1, Source: "v2fly-dlc", Adapter: "v2fly-dlc", Renderable: true, Packs: cached},
			}); err != nil {
				t.Fatal(err)
			}
			resolved, err := localconfig.Resolve(localconfig.ResolveOptions{
				Config: config, RulesCache: paths.cacheDir,
				SubscriptionNodes: []localconfig.SubscriptionNode{{Name: "HK fixture"}, {Name: "JP fixture"}},
				CapabilityNodes:   map[string][]string{"openai.chatgpt.oauth_statsig.v1": {"JP fixture"}},
			})
			if err != nil {
				t.Fatal(err)
			}
			result, err := Render(Options{
				Source: map[string]any{"proxies": []any{
					map[string]any{"name": "HK fixture", "type": "ss", "server": "127.0.0.1", "port": 1, "cipher": "aes-128-gcm", "password": "fixture"},
					map[string]any{"name": "JP fixture", "type": "ss", "server": "127.0.0.1", "port": 1, "cipher": "aes-128-gcm", "password": "fixture"},
				}},
				OutputPath: filepath.Join(paths.dir, "steam.yaml"), Selection: &resolved.Selection,
				RulesCacheDir: paths.cacheDir, RuntimeProfilePath: profile,
			})
			if err != nil {
				t.Fatal(err)
			}
			rendered := readTestYAML(t, result.OutputPath)
			steam := proxyGroupFromConfig(t, rendered, "🎮 Steam")
			steamExits := testStringSlice(steam["proxies"])
			if steam["type"] != "select" || len(steamExits) < 3 || steamExits[0] != "🌐 代理出口" || steamExits[1] != "⚡ 自动选择" || steamExits[2] != "🎯 手动选择" {
				t.Fatalf("Steam store selection changed: %+v", steam)
			}
			broadcast := proxyGroupFromConfig(t, rendered, "📺 Steam 直播")
			wantExits := []string{"DIRECT"}
			for _, exit := range steamExits {
				if exit != "DIRECT" {
					wantExits = append(wantExits, exit)
				}
			}
			if exits := testStringSlice(broadcast["proxies"]); broadcast["type"] != "select" || !reflect.DeepEqual(exits, wantExits) {
				t.Fatalf("broadcast selector = %+v, want Steam exits with DIRECT first: %+v", broadcast, wantExits)
			}
			renderedRules := testStringSlice(rendered["rules"])
			cdnIndex := indexOf(renderedRules, "DOMAIN-SUFFIX,steamcontent.com,DIRECT")
			downloadIndex := indexOf(renderedRules, "GEOSITE,category-game-platforms-download,DIRECT")
			steamIndex := indexOf(renderedRules, "GEOSITE,steam,🎮 Steam")
			if cdnIndex < len(LocalBaselineRuleLines()) || downloadIndex <= cdnIndex || steamIndex <= downloadIndex {
				t.Fatalf("Steam CDN/download/store order = %d/%d/%d", cdnIndex, downloadIndex, steamIndex)
			}
			for _, rule := range []string{
				"DOMAIN-SUFFIX,broadcast.steamcontent.com,📺 Steam 直播",
				"DOMAIN-SUFFIX,chat.steamcontent.com,📺 Steam 直播",
				"DOMAIN,broadcast.st.dl.eccdnx.com,📺 Steam 直播",
				"DOMAIN,steambroadcast.akamaized.net,📺 Steam 直播",
				"DOMAIN,steambroadcast-test.akamaized.net,📺 Steam 直播",
				"DOMAIN,steambroadcastchat.akamaized.net,📺 Steam 直播",
			} {
				if index := indexOf(renderedRules, rule); index < len(LocalBaselineRuleLines()) || index >= cdnIndex {
					t.Fatalf("dedicated broadcast rule %q at %d must precede shared CDN at %d", rule, index, cdnIndex)
				}
			}
			for _, tc := range []struct{ host, target string }{
				{"br1-hkg1.broadcast.steamcontent.com", "📺 Steam 直播"},
				{"valve500.chat.steamcontent.com", "📺 Steam 直播"},
				{"steambroadcastchat.akamaized.net", "📺 Steam 直播"},
				{"cache1-hkg1.steamcontent.com", "DIRECT"},
				{"cache12-hkg1.steamcontent.com", "DIRECT"},
				{"fastly.cdn.steampipe.steamcontent.com", "DIRECT"},
				{"store.steampowered.com", ""},
				{"steamcommunity.com", ""},
				{"steamcontent.com.example.org", ""},
				{"evilsteamcontent.com", ""},
			} {
				// Check the first applicable Steam DOMAIN rule, including overlapping
				// broadcast/CDN suffixes; GEOSITE membership belongs to the core data.
				var target string
				for _, line := range renderedRules {
					parts := strings.Split(line, ",")
					if len(parts) != 3 || !(parts[2] == "📺 Steam 直播" || (parts[1] == "steamcontent.com" && parts[2] == "DIRECT")) {
						continue
					}
					if (parts[0] == "DOMAIN" && tc.host == parts[1]) || (parts[0] == "DOMAIN-SUFFIX" && (tc.host == parts[1] || strings.HasSuffix(tc.host, "."+parts[1]))) {
						target = parts[2]
						break
					}
				}
				if target != tc.target {
					t.Errorf("Steam host %q target = %q, want %q", tc.host, target, tc.target)
				}
			}
			if !slices.Equal(renderedRules[:len(LocalBaselineRuleLines())], LocalBaselineRuleLines()) || renderedRules[len(renderedRules)-1] != "MATCH,DIRECT" {
				t.Fatal("Steam routing changed the local safety baseline or direct fallback")
			}
		})
	}
}
