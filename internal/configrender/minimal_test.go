package configrender

import (
	"path/filepath"
	"slices"
	"testing"

	"localclash/internal/localconfig"
	"localclash/internal/policytemplate"
	"localclash/internal/rules"
	"localclash/internal/runtimeprofile"
)

func TestRenderMinimalBaseRouting(t *testing.T) {
	config, _, err := policytemplate.Build(filepath.Join("..", "..", policytemplate.DefaultDir), policytemplate.TemplateMinimal)
	if err != nil {
		t.Fatal(err)
	}
	// Materialize every selected pack offline, including provider-backed rules.
	caches := map[string]rules.PackCache{}
	for _, p := range config.Packs {
		cache := caches[p.Source]
		cache.Source, cache.Adapter, cache.Version, cache.Renderable = p.Source, p.Source, 1, true
		component := rules.Component{ID: p.Pack, Behavior: "v2fly-dlc"}
		if p.Source != "v2fly-dlc" {
			component.Behavior, component.Format = "classical", "yaml"
			component.Path, component.URL = "./"+p.Pack+".yaml", "https://example.org/"+p.Pack+".yaml"
		}
		cache.Packs = append(cache.Packs, rules.Pack{ID: p.Pack, Renderable: true, Components: []rules.Component{component}})
		caches[p.Source] = cache
	}

	for _, tc := range []struct {
		core, autoType string
		nodes, regions []string
	}{
		{runtimeprofile.CoreMeta, "url-test", []string{"Other"}, nil},
		{runtimeprofile.CoreSmart, "smart", []string{"HK 01", "JP 01"}, []string{"🇭🇰 香港节点", "🇯🇵 日本节点"}},
	} {
		t.Run(tc.core, func(t *testing.T) {
			paths := writeRenderFixture(t)
			profile := filepath.Join(paths.dir, runtimeprofile.DefaultPath)
			if _, err := runtimeprofile.Configure(profile, runtimeprofile.ModeRouter, tc.core); err != nil {
				t.Fatal(err)
			}
			if err := rules.WritePackIndex(rules.PackIndexPath(paths.cacheDir), caches); err != nil {
				t.Fatal(err)
			}
			var nodes []localconfig.SubscriptionNode
			var proxies []any
			for _, name := range tc.nodes {
				nodes = append(nodes, localconfig.SubscriptionNode{Name: name})
				proxies = append(proxies, map[string]any{"name": name, "type": "ss", "server": "127.0.0.1", "port": 1, "cipher": "aes-128-gcm", "password": "fixture"})
			}
			resolved, err := localconfig.Resolve(localconfig.ResolveOptions{Config: config, RulesCache: paths.cacheDir, SubscriptionNodes: nodes})
			if err != nil {
				t.Fatal(err)
			}
			result, err := Render(Options{
				Source: map[string]any{"proxies": proxies}, OutputPath: filepath.Join(paths.dir, "minimal.yaml"),
				Selection: &resolved.Selection, RulesCacheDir: paths.cacheDir, RuntimeProfilePath: profile,
			})
			if err != nil {
				t.Fatal(err)
			}
			doc := readTestYAML(t, result.OutputPath)
			want := append([]string{"⚡ 自动选择", "🎯 手动选择"}, tc.regions...)
			selector := proxyGroupFromConfig(t, doc, "🌐 代理出口")
			if selector["type"] != "select" || !slices.Equal(testStringSlice(selector["proxies"]), want) {
				t.Fatalf("shared proxy selector = %v, want %v", selector, want)
			}
			if groups := proxyGroupNamesFromConfig(doc); len(groups) != len(want)+2 || !groups["DNSProxy"] {
				t.Fatalf("unexpected base groups: %v", groups)
			}
			dns := proxyGroupFromConfig(t, doc, "DNSProxy")
			if got := testStringSlice(dns["proxies"]); !slices.Equal(got, append([]string{"⚡ 自动选择"}, tc.regions...)) {
				t.Fatalf("unexpected DNS exits: %v", got)
			}
			for _, name := range append([]string{"⚡ 自动选择"}, tc.regions...) {
				if group := proxyGroupFromConfig(t, doc, name); group["type"] != tc.autoType {
					t.Errorf("%s type = %v, want %s", name, group["type"], tc.autoType)
				}
			}

			lines := testStringSlice(doc["rules"])
			baseline := LocalBaselineRuleLines()
			if len(lines) <= len(baseline) || !slices.Equal(lines[:len(baseline)], baseline) {
				t.Fatalf("missing local safety baseline: %v", lines)
			}
			last := len(baseline) - 1
			for _, rule := range []string{
				"DOMAIN,persistent.oaistatic.com,DIRECT",
				"DOMAIN-SUFFIX,steamcontent.com,DIRECT",
				"GEOSITE,category-ads-all,REJECT",
				"GEOSITE,category-game-platforms-download,DIRECT",
				"GEOSITE,openai,🌐 代理出口",
				"GEOSITE,steam,🌐 代理出口",
				"GEOSITE,apple-tvplus,🌐 代理出口",
				"GEOSITE,apple,DIRECT",
				"RULE-SET,syncnext_SyncnextUnbreak,DIRECT",
				"RULE-SET,syncnext_SyncnextProxy,🌐 代理出口",
				"GEOSITE,geolocation-!cn,🌐 代理出口",
				"GEOSITE,cn,DIRECT",
				"AND,((NETWORK,UDP),(DST-PORT,443)),REJECT",
				"GEOIP,cloudflare,🌐 代理出口,no-resolve",
				"MATCH,DIRECT",
			} {
				i := slices.Index(lines, rule)
				if i <= last {
					t.Fatalf("rule %q at %d must follow index %d", rule, i, last)
				}
				last = i
			}
			if last != len(lines)-1 {
				t.Fatal("direct fallback must be last")
			}
		})
	}
}
