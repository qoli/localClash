package configrender

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"localclash/internal/runtimeprofile"
	"localclash/internal/testutil"
)

func TestRenderRouterDNSFollowsLiveLANGateway(t *testing.T) {
	for _, core := range []string{runtimeprofile.CoreMeta, runtimeprofile.CoreSmart} {
		t.Run(core, func(t *testing.T) {
			paths := writeRenderFixture(t)
			profilePath := filepath.Join(paths.dir, runtimeprofile.DefaultPath)
			if _, err := runtimeprofile.Configure(profilePath, runtimeprofile.ModeRouter, core); err != nil {
				t.Fatal(err)
			}
			writeFile(t, paths.selection, `version: 1
proxy_groups:
  Auto:
    nodes: ["🇯🇵日本01 | JP"]
    auto: true
policy_groups:
  DNSProxy:
    exits: [Auto]
    manual: true
enabled_packs: []
`)
			opts := Options{SourcePath: paths.subscription, OutputPath: filepath.Join(paths.dir, "router.yaml"),
				PacksSelectionPath: paths.selection, RulesCacheDir: paths.cacheDir, RuntimeProfilePath: profilePath, Force: true}
			for _, gateway := range []string{"10.42.0.1", "172.22.8.254"} {
				testutil.OpenWrtLAN(t, `{"up":true,"ipv4-address":[{"address":"`+gateway+`","mask":24}],"route":[{"target":"0.0.0.0","nexthop":"192.0.2.1"}]}`)
				var observed []string
				opts.OnStage = func(event StageEvent) {
					if event.Stage == "resolve_router_lan_dns" && event.Event == "done" {
						observed, _ = event.Fields["nameservers"].([]string)
					}
				}
				result, err := Render(opts)
				if err != nil {
					t.Fatal(err)
				}
				dns := readTestYAML(t, result.OutputPath)["dns"].(map[string]any)
				policy := dns["nameserver-policy"].(map[string]any)
				for _, key := range []string{"*", "geosite:private"} {
					if want := []any{gateway + "#DIRECT"}; !reflect.DeepEqual(policy[key], want) {
						t.Fatalf("DNS policy[%q] = %#v, want live LAN %#v", key, policy[key], want)
					}
				}
				if !reflect.DeepEqual(observed, []string{gateway + "#DIRECT"}) {
					t.Fatalf("LAN DNS stage = %#v", observed)
				}
				data, err := os.ReadFile(result.OutputPath)
				if err != nil {
					t.Fatal(err)
				}
				for _, unwanted := range []string{"192.168.6.1", "192.0.2.1", runtimeprofile.LANGatewayDNSPlaceholder} {
					if strings.Contains(string(data), unwanted) {
						t.Fatalf("rendered DNS leaked %q", unwanted)
					}
				}
			}
		})
	}
}

func TestLANDNSNameservers(t *testing.T) {
	for _, tt := range []struct {
		name, status, problem string
		want                  []string
	}{
		{name: "aliases", status: `{"up":true,"ipv4-address":[{"address":"10.0.0.1"},{"address":"192.168.50.1"},{"address":"10.0.0.1"}]}`, want: []string{"10.0.0.1#DIRECT", "192.168.50.1#DIRECT"}},
		{name: "down", status: `{"up":false,"ipv4-address":[{"address":"10.0.0.1"}]}`, problem: "not up"},
		{name: "missing", status: `{"up":true,"inactive":{"ipv4-address":[{"address":"10.0.0.1"}]}}`, problem: "no active IPv4"},
		{name: "invalid", status: `{"up":true,"ipv4-address":[{"address":"10.0.0.1#Other"}]}`, problem: "invalid IPv4"},
		{name: "unspecified", status: `{"up":true,"ipv4-address":[{"address":"0.0.0.0"}]}`, problem: "invalid IPv4"},
		{name: "wrong family", status: `{"up":true,"ipv4-address":[{"address":"fd00::1"}]}`, problem: "invalid IPv4"},
		{name: "malformed", status: `{`, problem: "parse OpenWrt"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := lanDNSNameservers([]byte(tt.status))
			if tt.problem != "" {
				if err == nil || !strings.Contains(err.Error(), tt.problem) {
					t.Fatalf("nameservers = %v, error = %v; want %q", got, err, tt.problem)
				}
			} else if err != nil || !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("nameservers = %v, error = %v; want %v", got, err, tt.want)
			}
		})
	}
}

func TestRenderRouterDNSDiscoveryFailurePreservesConfig(t *testing.T) {
	for _, unavailable := range []bool{false, true} {
		t.Run(map[bool]string{false: "no address", true: "ubus unavailable"}[unavailable], func(t *testing.T) {
			paths := writeRenderFixture(t)
			profilePath := filepath.Join(paths.dir, runtimeprofile.DefaultPath)
			if _, err := runtimeprofile.Configure(profilePath, runtimeprofile.ModeRouter, ""); err != nil {
				t.Fatal(err)
			}
			if unavailable {
				t.Setenv("PATH", t.TempDir())
			} else {
				testutil.OpenWrtLAN(t, `{"up":true,"ipv4-address":[]}`)
			}
			output := filepath.Join(paths.dir, "router.yaml")
			writeFile(t, output, "previous validated config\n")
			_, err := Render(Options{SourcePath: paths.subscription, OutputPath: output, RuntimeProfilePath: profilePath, Force: true})
			if err == nil || !strings.Contains(err.Error(), "LAN") {
				t.Fatalf("LAN discovery error = %v", err)
			}
			data, readErr := os.ReadFile(output)
			if readErr != nil || string(data) != "previous validated config\n" {
				t.Fatalf("previous config = %q, error = %v", data, readErr)
			}
		})
	}
}

func TestRenderUserDNSDoesNotRequireOpenWrtLAN(t *testing.T) {
	paths := writeRenderFixture(t)
	profilePath := filepath.Join(paths.dir, runtimeprofile.DefaultPath)
	if _, err := runtimeprofile.Configure(profilePath, runtimeprofile.ModeRouter, ""); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(paths.dir, runtimeprofile.UserPath), `{"dns":{"enable":true,"nameserver-policy":{"*":["10.99.0.53#DIRECT"],"geosite:private":["10.99.0.54#DIRECT"]}}}`)
	t.Setenv("PATH", t.TempDir())
	result, err := Render(Options{SourcePath: paths.subscription, OutputPath: filepath.Join(paths.dir, "user.yaml"), RuntimeProfilePath: profilePath, Force: true})
	if err != nil {
		t.Fatal(err)
	}
	policy := readTestYAML(t, result.OutputPath)["dns"].(map[string]any)["nameserver-policy"].(map[string]any)
	if !reflect.DeepEqual(policy["*"], []any{"10.99.0.53#DIRECT"}) || !reflect.DeepEqual(policy["geosite:private"], []any{"10.99.0.54#DIRECT"}) {
		t.Fatalf("user DNS was changed: %#v", policy)
	}
}
