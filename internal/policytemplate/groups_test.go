package policytemplate

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestDefaultAndPoolOnlyGroups(t *testing.T) {
	dir := filepath.Join("..", "..", DefaultDir)
	base, _, err := Build(dir, TemplateMinimal)
	if err != nil {
		t.Fatal(err)
	}
	config, summary, err := Build(dir, TemplateLocalClashDefault)
	if err != nil {
		t.Fatal(err)
	}
	var required, defaults []string
	none := Choices{}
	for _, group := range summary.Groups {
		_, exists := config.PolicyGroups[group.Name]
		if exists != group.Enabled {
			t.Errorf("%s enabled = %t, found = %t", group.ID, group.Enabled, exists)
		}
		if group.Required {
			required = append(required, group.ID)
		} else if group.Enabled {
			defaults = append(defaults, group.ID)
			none[group.ID] = false
		}
	}
	if len(summary.Groups) != 34 || !slices.Equal(required, []string{"chatgpt", "smtp"}) || !slices.Equal(defaults, []string{"ai", "apple", "communication", "download", "games", "media"}) || len(config.PolicyGroups) != 10 {
		t.Fatalf("required %v, default %v, catalog size %d, active policies %d", required, defaults, len(summary.Groups), len(config.PolicyGroups))
	}
	for _, scenario := range []struct {
		media, netflix bool
		want           string
	}{
		{true, false, "🎞 媒体"}, {true, true, "🎬 Netflix"}, {false, true, "🎬 Netflix"}, {false, false, "🌐 代理出口"},
	} {
		c, _, err := BuildWithChoices(dir, TemplateLocalClashDefault, Choices{"media": scenario.media, "netflix": scenario.netflix})
		if err != nil {
			t.Fatal(err)
		}
		if got := packTarget(c.Packs, "v2fly-dlc", "netflix"); got != scenario.want {
			t.Errorf("%+v yielded %s", scenario, got)
		}
		if got := packTarget(c.Packs, "v2fly-dlc", "geolocation-!cn"); got != "🌐 代理出口" {
			t.Errorf("unexpected non-China target %s", got)
		}
	}
	c, _, err := BuildWithChoices(dir, TemplateLocalClashDefault, none)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.ProxyGroups) != 11 || len(c.PolicyGroups) != 4 || c.FallbackTarget != "DIRECT" {
		t.Fatalf("pool-only groups: %+v", c.PolicyGroups)
	}
	for i, p := range c.Packs {
		want := base.Packs[i]
		if want.Pack == "openai" {
			want.Target = "🤖 ChatGPT"
		}
		if p != want {
			t.Errorf("pack %d=%+v want %+v", i, p, want)
		}
	}
	for i, r := range c.CustomRules {
		want := base.CustomRules[i]
		if want.ID == "gmail-smtp-submission" {
			want.Target = "📧 SMTP"
		}
		if !reflect.DeepEqual(r, want) {
			t.Errorf("rule %d=%+v want %+v", i, r, want)
		}
	}
	if !reflect.DeepEqual(c.TransportRules, base.TransportRules) {
		t.Error("QUIC rule changed")
	}
}

func TestGroupChoicesAreNarrowAndIndependent(t *testing.T) {
	dir := filepath.Join("..", "..", DefaultDir)
	for _, id := range []string{"smtp", "chatgpt", "minimal", "DNSProxy", "unknown", "../groups/media"} {
		if _, _, err := BuildWithChoices(dir, TemplateLocalClashDefault, Choices{id: false}); err == nil {
			t.Errorf("accepted %q", id)
		}
	}
	if _, _, err := BuildWithChoices(dir, TemplateMinimal, Choices{"netflix": true}); err == nil {
		t.Fatal("minimal must not accept choices")
	}
	_, summary, err := Build(dir, TemplateLocalClashDefault)
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range summary.Groups {
		if g.Required {
			continue
		}
		choices := Choices{}
		for _, other := range summary.Groups {
			if !other.Required {
				choices[other.ID] = other.ID == g.ID
			}
		}
		c, _, err := BuildWithChoices(dir, TemplateLocalClashDefault, choices)
		if err != nil {
			t.Fatalf("enable only %s: %v", g.ID, err)
		}
		if len(c.PolicyGroups) != 5 || len(c.PolicyGroups[g.Name].Exits) == 0 {
			t.Fatalf("unexpected groups for %s", g.ID)
		}
	}
}

func TestInvalidGroupCatalogFailsBeforeImport(t *testing.T) {
	for _, tc := range []struct{ file, from, to string }{
		{"localclash-default.json", `"extends": "minimal"`, `"extends": "localclash-default"`},
		{"localclash-default.json", `"chatgpt",`, `"../chatgpt",`},
		{"groups/netflix.json", `"pack": "netflix"`, `"pack": "unknown"`},
		{"groups/netflix.json", `"pack": "netflix"`, `"pack": "openai"`},
		{"groups/netflix.json", `"pack": "netflix"`, `"pack": "netflix","target":"DIRECT"`},
		{"groups/netflix.json", `"fallback_group": "media"`, `"fallback_group": "netflix"`},
		{"groups/netflix.json", `"🎬 Netflix"`, `"DNSProxy"`},
		{"groups/netflix.json", `"🌐 代理出口"`, `"Missing"`},
		{"groups/ai.json", `"id": "ai"`, `"id": "media"`},
		{"pools/smtp.json", `"gmail-smtp-submission"`, `"missing"`},
		{"minimal.json", `"fallback_target": "DIRECT"`, `"fallback_target": "REJECT"`},
	} {
		t.Run(tc.file+tc.to, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.CopyFS(dir, os.DirFS(filepath.Join("..", "..", DefaultDir))); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, tc.file)
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			changed := strings.Replace(string(data), tc.from, tc.to, 1)
			if changed == string(data) {
				t.Fatal("stale fixture")
			}
			if err := os.WriteFile(path, []byte(changed), 0600); err != nil {
				t.Fatal(err)
			}
			if _, _, err := Build(dir, TemplateLocalClashDefault); err == nil {
				t.Fatal("accepted invalid catalog")
			}
			if _, _, err := PatchSources(dir, TemplateLocalClashDefault); err == nil {
				t.Fatal("registry accepted invalid catalog")
			}
		})
	}
}
