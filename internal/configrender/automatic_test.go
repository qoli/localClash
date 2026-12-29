package configrender

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"localclash/internal/mihomotest"
	"localclash/internal/poolcontract"
	"localclash/internal/rules"
	"localclash/internal/runtimeprofile"
	"localclash/internal/smartpolicy"
)

func TestSmartAutomaticProjectionAndMetaRoundTrip(t *testing.T) {
	paths := writeRenderFixture(t)
	profile := filepath.Join(paths.dir, runtimeprofile.DefaultPath)
	core := filepath.Join(paths.dir, runtimeprofile.SmartCorePath)
	if err := os.MkdirAll(filepath.Dir(core), 0755); err != nil {
		t.Fatal(err)
	}
	writeCore := func(path, version string) {
		t.Helper()
		if err := os.WriteFile(path, []byte("#!/bin/sh\nif [ \"$1\" = -v ]; then echo 'Mihomo Meta "+version+" linux arm64'; fi\nexit 0\n"), 0755); err != nil {
			t.Fatal(err)
		}
	}
	const supported = "smart-ud7c67333617e-p9d27a33bf650"
	const older = "smart-ud7c67333617e-p48ef9b33d8c4"
	const auto = poolcontract.AutomaticGroup
	const manual = "🎯 手动选择"
	full := []string{"Chained", "Standalone"}
	selection := rules.Selection{
		Version: 1, RequiredTargets: []string{auto, manual, "Service", "Dedicated", "Policy"},
		ProxyGroups: map[string]rules.ProxyGroup{
			auto:        {Auto: true, Nodes: slices.Clone(full), PrioritySortOnly: true, SmartPriority: []smartpolicy.Rule{{Label: "Other", Pattern: ".*", Factor: 1}}},
			manual:      {Manual: true, Nodes: []string{"Dialer", "Chained", "Standalone"}},
			"Service":   {Auto: true, PoolCapability: poolcontract.ChatGPTUSCapability},
			"Dedicated": {Smart: true, Nodes: []string{"Standalone"}},
		},
		PolicyGroups: map[string]rules.PolicyGroup{
			"Policy": {Smart: true, Exits: []string{auto, manual, "DIRECT"}},
		},
	}
	opts := Options{
		Source: map[string]any{"proxies": []any{
			map[string]any{"name": "Dialer", "type": "ss"},
			map[string]any{"name": "Chained", "type": "ss", "dialer-proxy": "Dialer"},
			map[string]any{"name": "Standalone", "type": "ss"},
		}},
		Selection: &selection, RulesCacheDir: paths.cacheDir, RuntimeProfilePath: profile,
		OutputPath: filepath.Join(paths.dir, "config.yaml"), Force: true,
	}
	if err := runtimeprofile.SetPoolsEnabled(profile, true); err != nil {
		t.Fatal(err)
	}
	render := func(flavor string) map[string]any {
		t.Helper()
		if _, err := runtimeprofile.Configure(profile, "", flavor); err != nil {
			t.Fatal(err)
		}
		if _, err := Render(opts); err != nil {
			t.Fatal(err)
		}
		doc := readTestYAML(t, opts.OutputPath)
		if g := proxyGroupFromConfig(t, doc, manual); g["type"] != "select" || !slices.Equal(testStringSlice(g["proxies"]), selection.ProxyGroups[manual].Nodes) {
			t.Fatalf("changed manual group %v", g)
		}
		if lines := testStringSlice(doc["rules"]); lines[len(lines)-1] != "MATCH,DIRECT" {
			t.Fatalf("lost default DIRECT: %v", lines)
		}
		return doc
	}
	assertBase := func(doc map[string]any, kind string, nodes []string) {
		t.Helper()
		g := proxyGroupFromConfig(t, doc, auto)
		if g["type"] != kind || !slices.Equal(testStringSlice(g["proxies"]), nodes) || g["use"] != nil || g["fallback-group"] != nil || proxyGroupNamesFromConfig(doc)[poolcontract.FullGroup] {
			t.Fatalf("unexpected base projection: %v", g)
		}
	}
	assertBase(render("smart"), "smart", full)
	writeCore(core, older)
	assertBase(render("smart"), "smart", full)
	writeCore(core, supported+"-extra")
	assertBase(render("smart"), "smart", full)
	writeCore(core, supported)
	doc := render("smart")
	for _, previous := range []string{
		"smart-ud7c67333617e-pb55facfc4ffd", "smart-ud7c67333617e-pcba9399b0557",
		"smart-ud7c67333617e-pc3460b29f616", "smart-ud7c67333617e-p99a889f8eb6d",
		"smart-ud7c67333617e-p81de96b3d010", "smart-ud7c67333617e-p8022e6397aeb",
	} {
		writeCore(core, previous)
		if got := render("smart"); !reflect.DeepEqual(got, doc) {
			t.Fatalf("Smart fallback projection differs between %s and %s", supported, previous)
		}
	}
	main := proxyGroupFromConfig(t, doc, auto)
	backup := proxyGroupFromConfig(t, doc, poolcontract.FullGroup)
	if main["proxies"] != nil || !slices.Equal(testStringSlice(main["use"]), []string{poolcontract.Automatic().Provider}) ||
		main["empty-fallback"] != "REJECT" || main["fallback-group"] != poolcontract.FullGroup ||
		main["exclude-filter"] != poolcontract.AutomaticExclude || !slices.Equal(testStringSlice(main["fallback-on"]), poolcontract.FallbackOn()) {
		t.Fatalf("primary %v", main)
	}
	if backup["hidden"] != true || backup["lazy"] != false || backup["type"] != "smart" || backup["use"] != nil || !slices.Equal(testStringSlice(backup["proxies"]), full) || backup["fallback-group"] != nil {
		t.Fatalf("backup %v", backup)
	}
	for _, key := range []string{"url", "interval", "policy-priority", "policy-priority-sort-only", "uselightgbm", "prefer-asn"} {
		if main[key] == nil || !reflect.DeepEqual(main[key], backup[key]) {
			t.Fatalf("lost %s primary=%v backup=%v", key, main, backup)
		}
	}
	if g := proxyGroupFromConfig(t, doc, "Policy"); !slices.Equal(testStringSlice(g["proxies"]), selection.PolicyGroups["Policy"].Exits) {
		t.Fatalf("backup leaked into policy %v", g)
	}
	input, err := poolcontract.ReadAutomatic(opts.OutputPath)
	if err != nil || input.Revision == "" || len(doc["proxy-providers"].(map[string]any)) != 2 {
		t.Fatalf("automatic input: %q, %v", input.Revision, err)
	}
	if _, err := os.Stat(filepath.Join(paths.dir, poolcontract.Directory)); !os.IsNotExist(err) {
		t.Fatal("rendering touched runtime provider data")
	}
	writeCore(core, older)
	if _, err := mihomotest.ValidateCached(t.Context(), mihomotest.ValidationOptions{CorePath: core, ConfigPath: opts.OutputPath, WorkDir: paths.dir}); err == nil || !strings.Contains(err.Error(), "fallback-group") {
		t.Fatalf("silent downgrade accepted: %v", err)
	}
	opts.StagedCore = filepath.Join(t.TempDir(), runtimeprofile.ManagedSmartCoreName)
	writeCore(opts.StagedCore, supported)
	if got := render("smart"); !reflect.DeepEqual(got, doc) {
		t.Fatal("staged core not used for update rendering")
	}
	opts.StagedCore = ""
	writeCore(core, supported)
	meta := render("meta")
	assertBase(meta, "url-test", full)
	if meta["proxy-providers"] != nil || meta[poolcontract.RevisionKey] != nil || meta[poolcontract.DisabledKey] != nil || meta["lgbm-url"] != nil {
		t.Fatal("Meta contains Smart-specific settings")
	}
	for _, name := range []string{auto, "Dedicated", "Policy", "Service"} {
		g := proxyGroupFromConfig(t, meta, name)
		if g["type"] != "url-test" || g["policy-priority"] != nil || g["empty-fallback"] != nil || g["uselightgbm"] != nil {
			t.Fatalf("Meta %s = %v", name, g)
		}
	}
	if !slices.Equal(testStringSlice(proxyGroupFromConfig(t, meta, "Service")["proxies"]), full) {
		t.Fatal("Meta service projection exposed a helper")
	}
	if got := render("smart"); !reflect.DeepEqual(got, doc) {
		t.Fatal("round trip changed Smart intent or pool preference")
	}
	disabled := false
	opts.PoolsEnabled = &disabled
	assertBase(render("smart"), "smart", full)
	opts.PoolsEnabled = nil
	selection.ProxyGroups[auto] = rules.ProxyGroup{Auto: true, Nodes: []string{"Standalone"}}
	assertBase(render("smart"), "smart", []string{"Standalone"})
}
