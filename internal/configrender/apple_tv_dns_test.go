package configrender

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"localclash/internal/runtimeprofile"
)

func TestRenderBuiltinRouterProxiedDNSPolicies(t *testing.T) {
	for _, core := range []string{runtimeprofile.CoreMeta, runtimeprofile.CoreSmart} {
		t.Run(core, func(t *testing.T) {
			paths := writeRenderFixture(t)
			profilePath := filepath.Join(paths.dir, runtimeprofile.DefaultPath)
			// Existing runtime selectors inherit embedded defaults without a user profile.
			writeFile(t, profilePath, `{"version":2,"mode":"router","core":"`+core+`"}`)
			writeFile(t, paths.selection, `version: 1
proxy_groups:
  "⚡ 自动选择":
    nodes: ["🇯🇵日本01 | JP"]
    auto: true
policy_groups:
  DNSProxy:
    exits: ["⚡ 自动选择"]
    manual: true
enabled_packs: []
`)
			result, err := Render(Options{
				SourcePath:         paths.subscription,
				OutputPath:         filepath.Join(paths.dir, "proxied-dns.yaml"),
				PacksSelectionPath: paths.selection,
				RulesCacheDir:      paths.cacheDir,
				RuntimeProfilePath: profilePath,
			})
			if err != nil {
				t.Fatal(err)
			}
			config := readTestYAML(t, result.OutputPath)
			dns := config["dns"].(map[string]any)
			cleanResolvers := []any{
				"https://8.8.8.8/dns-query#DNSProxy&ecs=0.0.0.0/0&ecs-override=true",
				"https://1.1.1.1/dns-query#DNSProxy&ecs=0.0.0.0/0&ecs-override=true",
			}
			if !reflect.DeepEqual(dns["direct-nameserver-clean"], cleanResolvers) {
				t.Fatalf("rendered clean DIRECT DNS = %#v, want %#v", dns["direct-nameserver-clean"], cleanResolvers)
			}
			if got := dnsProxyGroupReferences(dns["direct-nameserver-clean"]); !reflect.DeepEqual(got, []string{"DNSProxy"}) {
				t.Fatalf("clean DIRECT DNS proxy references = %#v, want DNSProxy without ECS parameters", got)
			}
			policy := dns["nameserver-policy"].(map[string]any)
			want := []any{"https://8.8.8.8/dns-query#DNSProxy&ecs=0.0.0.0/0&ecs-override=true"}
			for _, key := range []string{"geosite:geolocation-!cn", "geosite:apple-tvplus", "hls-svod-aoc-ap1.itunes.g.aaplimg.com", "updates.cdn-apple.com"} {
				if !reflect.DeepEqual(policy[key], want) {
					t.Errorf("rendered DNS policy[%q] = %#v, want %#v", key, policy[key], want)
				}
			}
			if dns["direct-nameserver-follow-policy"] != true || dns["ipv6"] != true {
				t.Fatalf("router direct DNS must follow policy with IPv6 enabled: %#v", dns)
			}
			if !reflect.DeepEqual(dns["direct-nameserver"], []any{"https://223.5.5.5/dns-query"}) {
				t.Fatalf("direct fallback DNS = %#v, want AliDNS DoH", dns["direct-nameserver"])
			}
			for _, broad := range []string{"geosite:apple", "+.apple.com", "+.aaplimg.com", "+.itunes.g.aaplimg.com", "+.cdn-apple.com"} {
				if _, exists := policy[broad]; exists {
					t.Errorf("Apple CDN DNS policy must not include broad Apple scope %q", broad)
				}
			}
			if got := dnsProxyGroupReferences(policy); !reflect.DeepEqual(got, []string{"DNSProxy"}) {
				t.Fatalf("DNS policy proxy references = %#v, want DNSProxy without ECS parameters", got)
			}
			if !proxyGroupNamesFromConfig(config)["DNSProxy"] {
				t.Fatal("router DNS references an unrendered proxy group")
			}
			rules := testStringSlice(config["rules"])
			if rules[len(rules)-1] != "MATCH,DIRECT" || proxyGroupNamesFromConfig(config)["DIRECT"] {
				t.Fatal("router DNS policies must retain builtin DIRECT and the direct catch-all")
			}
			data, err := os.ReadFile(result.OutputPath)
			if err != nil {
				t.Fatal(err)
			}
			text := string(data)
			appleTV := strings.Index(text, "geosite:apple-tvplus:")
			nonChina := strings.Index(text, "geosite:geolocation-!cn:")
			gfw := strings.Index(text, "geosite:gfw:")
			china := strings.Index(text, "geosite:cn:")
			if appleTV >= nonChina || nonChina >= gfw || gfw >= china {
				t.Fatal("serialized DNS policy order must be Apple TV, non-China, GFW, then China")
			}
		})
	}
}
