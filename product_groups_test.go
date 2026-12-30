package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"localclash/internal/configpatch"
	"localclash/internal/localconfig"
	"localclash/internal/policytemplate"
	"localclash/internal/rules"
	"localclash/internal/runtimeprofile"
)

func groupWorkspace(t *testing.T) configpatch.ImportTemplateOptions {
	t.Helper()
	dir := t.TempDir()
	templates := filepath.Join(dir, policytemplate.DefaultDir)
	if err := os.CopyFS(templates, os.DirFS(policytemplate.DefaultDir)); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	t.Setenv("LOCALCLASH_WORKDIR", dir)
	if _, err := runtimeprofile.Configure(runtimeprofile.DefaultPath, "normal", "meta"); err != nil {
		t.Fatal(err)
	}
	writeMainExecutableCore(t, runtimeprofile.MetaCorePath, "Mihomo groups fixture")
	writeMainTestFile(t, "subscription.gob", `proxies:
  - name: US test
    type: ss
    server: 127.0.0.1
    port: 443
    cipher: aes-128-gcm
    password: fixture
`)
	c, _, err := policytemplate.Build(templates, policytemplate.TemplateMinimal)
	if err != nil {
		t.Fatal(err)
	}
	caches := map[string]rules.PackCache{}
	for _, p := range c.Packs {
		item := caches[p.Source]
		item.Source, item.Adapter, item.Renderable, item.Version = p.Source, p.Source, true, 1
		component := rules.Component{ID: p.Pack, Behavior: "v2fly-dlc"}
		if p.Source != "v2fly-dlc" {
			component.Behavior, component.Format, component.Path, component.URL = "classical", "yaml", "./"+p.Pack+".yaml", "https://example.org/"+p.Pack+".yaml"
		}
		item.Packs = append(item.Packs, rules.Pack{ID: p.Pack, Renderable: true, Components: []rules.Component{component}})
		caches[p.Source] = item
	}
	if err := rules.WritePackIndex(rules.PackIndexPath(filepath.Join(dir, ".runtime", "rules", "packs")), caches); err != nil {
		t.Fatal(err)
	}
	opts := configpatch.ImportTemplateOptions{RegistryDir: filepath.Join(dir, configpatch.RegistryDirName), ConfigPath: filepath.Join(dir, "localclash-intent.json"), PolicyTemplatesDir: templates, PolicyTemplate: policytemplate.TemplateLocalClashDefault, SkipArtifactBuild: true}
	writeMainTestFile(t, filepath.Join(opts.RegistryDir, "user.office_office.json"), `{"version":1,"patch_id":"user.office","source":"user","title":"Office","order_id":"1000.000000","status":"enabled","overlay":{"policy_groups":[{"id":"Office","mode":"manual","exits":["🎯 手动选择"]}]}}`)
	if _, err := configpatch.ImportPolicyTemplate(t.Context(), opts); err != nil {
		t.Fatal(err)
	}
	return opts
}

func runGroups(t *testing.T, success bool, args ...string) (productGroupStatus, bool) {
	t.Helper()
	output, err := captureStdoutAllowError(t, func() error { return run(append(append([]string{"config", "groups"}, args...), "--json")) })
	var result struct {
		OK      bool               `json:"ok"`
		Changed bool               `json:"changed"`
		Status  productGroupStatus `json:"status"`
	}
	if decodeErr := json.Unmarshal([]byte(output), &result); decodeErr != nil || success != (err == nil) || success != result.OK {
		t.Fatalf("config groups %v: %v, %v, response %.300s", args, err, decodeErr, output)
	}
	return result.Status, result.Changed
}

func TestVerifyGroupRulesChecksTheLiveController(t *testing.T) {
	const present = `{"rules":[{"proxy":"🎬 Netflix"},{"type":"Match","proxy":"DIRECT"}]}`
	const removed = `{"rules":[{"proxy":"🎞 媒体"},{"type":"Match","proxy":"DIRECT"}]}`
	for _, tc := range []struct {
		name, body  string
		enabled, ok bool
	}{
		{"added", present, true, true},
		{"removed", removed, false, true},
		{"stale add", removed, true, false},
		{"stale removal", present, false, false},
		{"wrong fallback", `{"rules":[{"proxy":"🎬 Netflix"}]}`, true, false},
		{"direct without match", `{"rules":[{"type":"GeoIP","proxy":"DIRECT"}]}`, false, false},
		{"empty", `{"rules":[]}`, false, false},
		{"incomplete", `{"rules":[`, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/rules" || r.Header.Get("Authorization") != "Bearer fixture" {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
				}
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()
			path := filepath.Join(t.TempDir(), "config.yaml")
			writeMainTestFile(t, path, "external-controller: "+strings.TrimPrefix(server.URL, "http://")+"\nsecret: fixture\n")
			if err := verifyGroupRules(t.Context(), path, "🎬 Netflix", tc.enabled); (err == nil) != tc.ok {
				t.Fatalf("verifyGroupRules returned %v, want success=%v", err, tc.ok)
			}
		})
	}
}

func TestProductGroupDecisionsAndRollback(t *testing.T) {
	opts := groupWorkspace(t)
	status, changed := runGroups(t, true)
	if !status.Supported || changed || len(status.Groups) != 34 {
		t.Fatalf("unexpected groups %v, changed %t", status, changed)
	}
	for _, bad := range [][]string{
		{"--remove", "chatgpt"}, {"--remove", "smtp"}, {"--remove", "DNSProxy"},
		{"--add", "../media"}, {"--remove", "apple", "--add", "media"},
		{"--add", "netflix", "--add", "youtube"}, {"--remove", "ai", "--remove", "apple"},
		{"--add", ""}, {"--edit", "apple"},
	} {
		runGroups(t, false, bad...)
	}
	if _, err := os.Stat(policytemplate.ChoicesFilename); !os.IsNotExist(err) {
		t.Fatal("invalid operations persisted choices")
	}
	if _, changed := runGroups(t, true, "--add", "netflix"); !changed {
		t.Fatal("could not add Netflix")
	}
	if _, changed := runGroups(t, true, "--add", "netflix"); changed {
		t.Fatal("repeated add was not a no-op")
	}
	runGroups(t, true, "--remove", "ai")
	if _, _, err := configpatch.RefreshSelectedPolicyTemplate(t.Context(), opts.RegistryDir, opts.PolicyTemplatesDir, opts.ConfigPath); err != nil {
		t.Fatal(err)
	}
	check := func() {
		t.Helper()
		choices, err := policytemplate.LoadChoices(".")
		if err != nil || !reflect.DeepEqual(choices, policytemplate.Choices{"netflix": true, "ai": false}) {
			t.Fatalf("choices = %v, err=%v", choices, err)
		}
		config, err := localconfig.Load(opts.ConfigPath)
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range []string{"Office", "🎬 Netflix", "🤖 ChatGPT", "📧 SMTP", "🌐 代理出口"} {
			if _, ok := config.PolicyGroups[id]; !ok {
				t.Errorf("missing %s", id)
			}
		}
		if _, ok := config.PolicyGroups["🧠 AI"]; ok {
			t.Error("removed default returned")
		}
	}
	check()
	snapshot := func() map[string]string {
		t.Helper()
		files := map[string]string{}
		names, err := filepath.Glob(filepath.Join(opts.RegistryDir, "*.json"))
		if err != nil {
			t.Fatal(err)
		}
		for _, path := range append(names, policytemplate.ChoicesFilename, opts.ConfigPath, "localclash-packs.gob", ".runtime/mihomo/config.yaml", ".runtime/mihomo/config-test-attestation.json") {
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			files[path] = string(data)
		}
		return files
	}
	prior := snapshot()
	writeMainTestFile(t, runtimeprofile.MetaCorePath, "#!/bin/sh\nexit 1\n")
	runGroups(t, false, "--remove", "netflix")
	check()
	if !reflect.DeepEqual(prior, snapshot()) {
		t.Fatal("failed validation changed a registry, setting or generated file")
	}
	opts.PolicyTemplate = policytemplate.TemplateMinimal
	if _, err := configpatch.ImportPolicyTemplate(t.Context(), opts); err != nil {
		t.Fatal(err)
	}
	if got, _ := runGroups(t, true); got.Supported || len(got.Groups) > 0 {
		t.Fatal("minimal exposed selectable groups")
	}
	runGroups(t, false, "--add", "github")
	opts.PolicyTemplate = policytemplate.TemplateLocalClashDefault
	if _, err := configpatch.ImportPolicyTemplate(t.Context(), opts); err != nil {
		t.Fatal(err)
	}
	check()
	// An explicit patch reset removes the MCP overlay, but cannot replace
	// the independently saved LuCI decisions.
	opts.ResetPatches = true
	if _, err := configpatch.ImportPolicyTemplate(t.Context(), opts); err != nil {
		t.Fatal(err)
	}
	cfg, err := localconfig.Load(opts.ConfigPath)
	if err != nil || cfg.PolicyGroups["Office"].Mode != "" || cfg.PolicyGroups["🧠 AI"].Mode != "" || cfg.PolicyGroups["🎬 Netflix"].Mode != "manual" {
		t.Fatalf("patch reset crossed ownership boundaries: %v", err)
	}
}

func TestProductGroupRemovalReportsDependentPatchAndRestoresChoice(t *testing.T) {
	opts := groupWorkspace(t)
	writeMainTestFile(t, filepath.Join(opts.RegistryDir, "user.office_office.json"), `{"version":1,"patch_id":"user.office","source":"user","title":"Office","order_id":"1000.000000","status":"enabled","overlay":{"policy_groups":[{"id":"Office","mode":"manual","exits":["🎞 媒体"]}]}}`)
	if _, err := configpatch.ImportPolicyTemplate(t.Context(), opts); err != nil {
		t.Fatal(err)
	}
	output, err := captureStdoutAllowError(t, func() error {
		return run([]string{"config", "groups", "--remove", "media", "--json"})
	})
	var result struct {
		Code    string                           `json:"code"`
		Details configpatch.GroupDependencyError `json:"details"`
	}
	if err == nil || json.Unmarshal([]byte(output), &result) != nil || result.Code != "policy_group_in_use" ||
		result.Details.PatchID != "user.office" || result.Details.Group != "🎞 媒体" {
		t.Fatalf("unexpected group dependency error: %v, %s", err, output)
	}
	if _, err := os.Stat(policytemplate.ChoicesFilename); !os.IsNotExist(err) {
		t.Fatal("rejected removal persisted a choice")
	}
	if status, _ := runGroups(t, true); !status.Supported {
		t.Fatal("rejected removal left template out of sync")
	}
}

func TestSubscriptionRefreshPreservesChoicesAndCanKeepInstalledPolicy(t *testing.T) {
	opts := groupWorkspace(t)
	runGroups(t, true, "--remove", "ai")
	runGroups(t, true, "--add", "netflix")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("proxies:\n  - {name: US, type: ss, server: 127.0.0.1, port: 443, cipher: aes-128-gcm, password: fixture}\n"))
	}))
	defer server.Close()
	writeMainTestFile(t, "sub.json", `{"version":1,"uris":["`+server.URL+`/sub"]}`)
	captureStdout(t, func() error { return run([]string{"subscription", "set", "--input", "sub.json", "--json"}) })
	path := filepath.Join(opts.PolicyTemplatesDir, "groups", "netflix.json")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Replace(string(data), "🎬 Netflix", "New Netflix", 1)), 0644); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ keep, group string }{{"1", "🎬 Netflix"}, {"", "New Netflix"}} {
		t.Setenv("LOCALCLASH_KEEP_POLICY_PATCHES", tc.keep)
		captureStdout(t, func() error { return run([]string{"subscription", "refresh", "--json"}) })
		status, _ := runGroups(t, true)
		if tc.keep == "1" {
			if status.Supported || status.Groups == nil || len(status.Groups) != 0 {
				t.Fatal("out-of-sync catalog exposed as the active template")
			}
			runGroups(t, false, "--remove", "apple")
		} else if !status.Supported || len(status.Groups) == 0 {
			t.Fatal("catalog unavailable after explicit sync")
		}
		cfg, err := localconfig.Load(opts.ConfigPath)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.PolicyGroups[tc.group].Mode != "manual" || cfg.PolicyGroups["Office"].Mode != "manual" || cfg.PolicyGroups["🧠 AI"].Mode != "" || cfg.PolicyGroups["🍎 Apple"].Mode != "manual" {
			t.Fatalf("bad policy after keep=%s", tc.keep)
		}
	}
	// Even a legacy one-click request must never reset user patches.
	t.Setenv("LOCALCLASH_UPDATE_PHASE_FILE", filepath.Join(filepath.Dir(opts.ConfigPath), "phase"))
	writeMainTestFile(t, "oneclick.json", `{"version":1,"template":"localclash-default","runtime_profile":"normal","core":"meta","refresh_subscription":true,"reset_patches":true}`)
	captureStdout(t, func() error { return run([]string{"config", "apply-template", "--input", "oneclick.json", "--json"}) })
	config, err := localconfig.Load(opts.ConfigPath)
	if err != nil || config.PolicyGroups["Office"].Mode != "manual" || config.PolicyGroups["New Netflix"].Mode != "manual" || config.PolicyGroups["🧠 AI"].Mode != "" {
		t.Fatalf("one-click reset user decisions: %v", err)
	}
}
