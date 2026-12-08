package policytemplate

import (
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"localclash/internal/localconfig"
)

// These observable matches follow the pinned Aethersailor selectors cited in
// internal/regionname/patterns.go, including their intentional case distinctions.
type regionNameCase struct {
	name      string
	countries []string
}

func regionNameCases() []regionNameCase {
	cases := []regionNameCase{
		{"香港 Plus 01", []string{"HK"}},
		{"日本 PLUS 02", []string{"JP"}},
		{"新加坡 plus 03", []string{"SG"}},
		{"🇭🇰 01", []string{"HK"}},
		{"🇺🇸 01", []string{"US"}},
		{"🇯🇵 01", []string{"JP"}},
		{"🇸🇬 01", []string{"SG"}},
		{"🇹🇼 01", []string{"TW"}},
		{"🇼🇸 01", []string{"TW"}},
		{"🇰🇷 01", []string{"KR"}},
		{"九龙01", []string{"HK"}},
		{"Kowloon 01", []string{"HK"}},
		{"HONG KONG 01", []string{"HK"}},
		{"hongkong 01", []string{"HK"}},
		{"HKG 01", []string{"HK"}},
		{"美国01", []string{"US"}},
		{"美國02", []string{"US"}},
		{"洛杉矶03", []string{"US"}},
		{"United States 01", []string{"US"}},
		{"UnitedStates 02", []string{"US"}},
		{"UNITED STATES 03", []string{"US"}},
		{"America 04", []string{"US"}},
		{"USA 05", []string{"US"}},
		{"SFO 06", []string{"US"}},
		{"LAX 07", []string{"US"}},
		{"NRT 01", []string{"JP"}},
		{"JPN 02", []string{"JP"}},
		{"JAPAN 03", []string{"JP"}},
		{"Kansai 04", []string{"JP"}},
		{"狮城01", []string{"SG"}},
		{"SIN 02", []string{"SG"}},
		{"SINGAPORE 03", []string{"SG"}},
		{"台灣01", []string{"TW"}},
		{"新北02", []string{"TW"}},
		{"TPE 03", []string{"TW"}},
		{"TWN 04", []string{"TW"}},
		{"ROC 05", []string{"TW"}},
		{"韓國01", []string{"KR"}},
		{"首尔02", []string{"KR"}},
		{"KOREA 03", []string{"KR"}},
		{"Chuncheon 04", []string{"KR"}},
		{"ICN 05", []string{"KR"}},
		{"US HK", []string{"US", "HK"}},
		{"中US01中", []string{"US"}},
		{"中HK01", []string{"HK"}},
		{"中JP01中", []string{"JP"}},
		{"中SG01中", []string{"SG"}},
		{"中TW01中", []string{"TW"}},
		{"中KR01中", []string{"KR"}},
		{"TW US ambiguous", []string{"TW", "US"}},
		{"🇺🇸 台灣", []string{"US", "TW"}},
		{"日01", []string{"JP"}},
		{"-日本01", []string{"JP"}},
		{"尼日本01", []string{"JP"}},
		{"尼日日", []string{"JP"}},
		{"尼日\n日", []string{"JP"}},
		{"日\n尼日", []string{"JP"}},
		{"sshkey", []string{"HK"}}, // The source explicitly includes unbounded hk.
		{"Plus", nil},
		{"PLUS", nil},
		{"plus", nil},
		{"ASUS-01", nil},
		{"AUS-01", nil},
		{"USWest-01", nil},
		{"US01A", nil},
		{"中US01A中", nil},
		{"business", nil},
		{"process", nil},
		{"relax", nil},
		{"network", nil},
		{"AUSTIN", nil},
		{"XSGY", nil},
		{"ordinary hostname exit", nil},
		{"united states 01", nil},
		{"america 01", nil},
		{"japan 01", nil},
		{"singapore 01", nil},
		{"taiwan 01", nil},
		{"korea 01", nil},
		{"獅城01", nil},
		{"尼日利亚", nil},
		{"印尼日惹", nil},
		{"-日常", nil},
		{"尼日", nil},
	}
	for _, code := range []string{"HK", "US", "JP", "SG", "TW", "KR"} {
		for _, suffix := range []string{"", "01", "-01", "_01", " 01", "01IEPL", "01-IEPL", "01_IEPL", "01 IEPL"} {
			cases = append(cases, regionNameCase{"[01] " + code + suffix, []string{code}})
		}
		var lowerWant []string
		if code == "HK" {
			lowerWant = []string{"HK"} // hk is an explicit source alias.
		}
		cases = append(cases, regionNameCase{strings.ToLower(code) + "01", lowerWant})
	}
	return cases
}

func TestDefaultRegionalSelectorsFollowAethersailorNames(t *testing.T) {
	config, _, err := Build(filepath.Join("..", "..", DefaultDir), TemplateLocalClashDefault)
	if err != nil {
		t.Fatal(err)
	}
	groups := map[string]string{
		"HK": "🇭🇰 香港节点", "US": "🇺🇸 美国节点", "JP": "🇯🇵 日本节点",
		"SG": "🇸🇬 新加坡节点", "TW": "🇹🇼 台湾节点", "KR": "🇰🇷 韩国节点",
	}
	selectedConfig := localconfig.Config{ProxyGroups: map[string]localconfig.ProxyGroup{}}
	for _, groupID := range groups {
		group := config.ProxyGroups[groupID]
		if group.Match == nil || !group.Match.CaseSensitive {
			t.Fatalf("%s must preserve the source's explicit case matching", groupID)
		}
		selectedConfig.ProxyGroups[groupID] = group
	}
	cases := regionNameCases()
	nodes := make([]localconfig.SubscriptionNode, len(cases))
	for i, sample := range cases {
		nodes[i] = localconfig.SubscriptionNode{Name: sample.name, Type: "ss"}
	}
	resolved, err := localconfig.Resolve(localconfig.ResolveOptions{Config: selectedConfig, SubscriptionNodes: nodes})
	if err != nil {
		t.Fatal(err)
	}
	for _, sample := range cases {
		t.Run(sample.name, func(t *testing.T) {
			for code, groupID := range groups {
				got := slices.Contains(resolved.Selection.ProxyGroups[groupID].Nodes, sample.name)
				if want := slices.Contains(sample.countries, code); got != want {
					t.Errorf("%s contains %q = %v, want %v", groupID, sample.name, got, want)
				}
			}
		})
	}
}

func TestTemplateSmartNamePrioritiesAgreeWithRegionalSelectors(t *testing.T) {
	for _, templateID := range []string{TemplateLocalClashDefault, TemplateMinimal} {
		t.Run(templateID, func(t *testing.T) {
			config, _, err := Build(filepath.Join("..", "..", DefaultDir), templateID)
			if err != nil {
				t.Fatal(err)
			}
			priority := config.ProxyGroups["⚡ 自动选择"].SmartPriority
			for _, rule := range priority {
				if rule.Label == "Other" {
					continue
				}
				re, err := regexp.Compile(rule.Pattern)
				if err != nil {
					t.Fatal(err)
				}
				for _, sample := range regionNameCases() {
					if got, want := re.MatchString(sample.name), slices.Contains(sample.countries, rule.Label); got != want {
						t.Errorf("priority %s matches %q = %v, want %v", rule.Label, sample.name, got, want)
					}
				}
			}
		})
	}
}
