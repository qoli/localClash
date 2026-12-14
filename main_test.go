package main

import (
	"context"
	"crypto/sha256"
	"encoding/gob"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"localclash/internal/appinit"
	"localclash/internal/capability"
	"localclash/internal/configpatch"
	"localclash/internal/coredownload"
	"localclash/internal/customsites"
	"localclash/internal/customsitesapply"
	"localclash/internal/dashboard"
	"localclash/internal/localconfig"
	"localclash/internal/mihomoapi"
	"localclash/internal/mihomotest"
	"localclash/internal/policytemplate"
	"localclash/internal/poolcontract"
	"localclash/internal/poollaunch"
	"localclash/internal/rules"
	"localclash/internal/runtimeprofile"
	"localclash/internal/subscriptions"
	"localclash/internal/testutil"

	"gopkg.in/yaml.v3"
)

func TestRunResetDoesNotBootstrapRuntimeFirst(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	if err := run([]string{"reset", "--dry-run"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(".runtime"); !os.IsNotExist(err) {
		t.Fatalf("reset should run before bootstrap creates .runtime, err=%v", err)
	}
}

func TestProductSubscriptionStageLoggerWritesShareableJSONL(t *testing.T) {
	var output strings.Builder
	logger := productSubscriptionStageLogger(&output)
	logger(subscriptions.StageEvent{
		Stage:      "fetch_subscription_response",
		Event:      "error",
		DurationMS: 12,
		Error:      "subscription 07 request failed: HTTP 400 Bad Request",
		Fields: map[string]any{
			"display_id":  "07",
			"uri":         "https://example.com/sub?...",
			"status_code": 400,
		},
	})

	var record map[string]any
	if err := json.Unmarshal([]byte(output.String()), &record); err != nil {
		t.Fatalf("subscription stage log = %q, error = %v", output.String(), err)
	}
	if record["component"] != "subscription_refresh" || record["stage"] != "fetch_subscription_response" || record["event"] != "error" {
		t.Fatalf("stage log = %+v, want subscription refresh error identity", record)
	}
	if record["display_id"] != "07" || record["uri"] != "https://example.com/sub?..." || record["status_code"] != float64(400) {
		t.Fatalf("stage log = %+v, want display ID, URI, and HTTP status", record)
	}
}

func TestRunRuntimeStatusPrintsJSONEnvelope(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("runtime process-name discovery requires procfs")
	}
	dir := t.TempDir()
	t.Chdir(dir)

	workDir := filepath.Join(".runtime", "mihomo")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(workDir, "config.yaml")
	if err := os.MkdirAll(filepath.Dir(config), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config, []byte("external-controller: 127.0.0.1:9090\nexternal-ui: ui/zashboard\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	core := filepath.Join("bin", "linux-"+runtime.GOARCH, "lc-mihomo-meta")
	cmd := startFakeRuntime(t, core, workDir, config)

	output := captureStdout(t, func() error {
		return run([]string{"runtime", "status", "--json"})
	})
	var result struct {
		OK     bool `json:"ok"`
		Status struct {
			Running       bool   `json:"running"`
			PID           int    `json:"pid"`
			ExternalUIURL string `json:"external_ui_url"`
		} `json:"status"`
	}
	if err := json.Unmarshal([]byte(output), &result); err != nil {
		t.Fatalf("status JSON = %q, error = %v", output, err)
	}
	if !result.OK || !result.Status.Running || result.Status.PID != cmd.Process.Pid || result.Status.ExternalUIURL != "http://127.0.0.1:9090/ui" {
		t.Fatalf("status result = %+v, want current pid and external UI", result)
	}
}

func TestRunCustomSitesListReportsUninitializedAuthoritativeSnapshot(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	output := captureStdout(t, func() error {
		return run([]string{"custom-sites", "list", "--json"})
	})
	var result struct {
		OK          bool `json:"ok"`
		CustomSites struct {
			Initialized  bool   `json:"initialized"`
			ProxyCount   int    `json:"proxy_count"`
			DirectCount  int    `json:"direct_count"`
			RejectCount  int    `json:"reject_count"`
			ProxySHA256  string `json:"proxy_sha256"`
			DirectSHA256 string `json:"direct_sha256"`
			RejectSHA256 string `json:"reject_sha256"`
		} `json:"custom_sites"`
	}
	if err := json.Unmarshal([]byte(output), &result); err != nil {
		t.Fatalf("custom-sites list JSON = %q, error = %v", output, err)
	}
	if !result.OK || result.CustomSites.Initialized || result.CustomSites.ProxyCount != 0 || result.CustomSites.DirectCount != 0 || result.CustomSites.RejectCount != 0 || result.CustomSites.ProxySHA256 != "" || result.CustomSites.DirectSHA256 != "" || result.CustomSites.RejectSHA256 != "" {
		t.Fatalf("result = %+v, want explicit uninitialized empty snapshot", result)
	}
}

func TestRunCustomSitesTransactFailureKeepsTopLevelContract(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	input := filepath.Join(dir, "operation.json")
	if err := os.WriteFile(input, []byte(`{"version":1,"operation":"add","pattern":"abc.com","route":"proxy"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	output, err := captureStdoutAllowError(t, func() error {
		return run([]string{"custom-sites", "transact", "--input", input, "--json"})
	})
	if err == nil {
		t.Fatal("transaction should fail without subscription/runtime prerequisites")
	}
	var result struct {
		OK          bool            `json:"ok"`
		Summary     string          `json:"summary"`
		CustomSites json.RawMessage `json:"custom_sites"`
		Apply       json.RawMessage `json:"apply"`
	}
	if decodeErr := json.Unmarshal([]byte(output), &result); decodeErr != nil {
		t.Fatalf("transaction error JSON = %q, error = %v", output, decodeErr)
	}
	if result.OK || result.Summary == "" || len(result.CustomSites) == 0 || len(result.Apply) == 0 {
		t.Fatalf("result = %+v, want top-level summary/custom_sites/apply", result)
	}
}

func TestVerifyCustomSitesRuntimeReadBackRequiresSemanticOrderAndGroups(t *testing.T) {
	pair := customsites.EmptyState()
	pair.Direct.Entries = []customsites.Entry{{ID: "old", Match: customsites.MatchFull, Pattern: "abc.com", Sequence: 1, AddedAt: "2026-08-01T00:00:00Z"}}
	pair.Proxy.Entries = []customsites.Entry{{ID: "new", Match: customsites.MatchWildcard, Pattern: "abc.*cdn.com", Sequence: 2, AddedAt: "2026-08-05T00:00:00Z"}}
	proxies := mihomoapi.Response{JSON: map[string]any{"proxies": map[string]any{
		customsites.ProxyPolicyGroup:  map[string]any{},
		customsites.DirectPolicyGroup: map[string]any{},
		customsites.RejectPolicyGroup: map[string]any{"all": []any{"REJECT"}, "now": "REJECT"},
	}}}
	rules := mihomoapi.Response{JSON: map[string]any{"rules": []any{
		map[string]any{"type": "DomainWildcard", "payload": "abc.*cdn.com", "proxy": customsites.ProxyPolicyGroup},
		map[string]any{"type": "DomainSuffix", "payload": "abc.com", "proxy": customsites.DirectPolicyGroup},
	}}}
	if err := customsitesapply.VerifyRuntimeReadBack(pair, rules, proxies); err != nil {
		t.Fatal(err)
	}
	raw := rules.JSON.(map[string]any)["rules"].([]any)
	plainRule := raw[1].(map[string]any)
	plainRule["type"] = "Domain"
	if err := customsitesapply.VerifyRuntimeReadBack(pair, rules, proxies); err == nil || !strings.Contains(err.Error(), "rule 2 mismatch") {
		t.Fatalf("error = %v, want stale exact-domain type mismatch", err)
	}
	plainRule["type"] = "DomainSuffix"
	raw[0], raw[1] = raw[1], raw[0]
	if err := customsitesapply.VerifyRuntimeReadBack(pair, rules, proxies); err == nil || !strings.Contains(err.Error(), "rule 1 mismatch") {
		t.Fatalf("error = %v, want semantic order mismatch", err)
	}
}

func TestVerifyCustomSitesRuntimeReadBackAcceptsUninitializedAbsence(t *testing.T) {
	pair := customsites.State{Initialized: false}
	proxies := mihomoapi.Response{JSON: map[string]any{"proxies": map[string]any{}}}
	rules := mihomoapi.Response{JSON: map[string]any{"rules": []any{}}}
	if err := customsitesapply.VerifyRuntimeReadBack(pair, rules, proxies); err != nil {
		t.Fatal(err)
	}
	proxies.JSON.(map[string]any)["proxies"].(map[string]any)[customsites.ProxyPolicyGroup] = map[string]any{}
	if err := customsitesapply.VerifyRuntimeReadBack(pair, rules, proxies); err == nil || !strings.Contains(err.Error(), "unexpectedly retains") {
		t.Fatalf("error = %v, want stale reserved group failure", err)
	}
}

func TestWaitForCustomSitesRuntimeReadBackRetriesStaleControllerState(t *testing.T) {
	pair := customsites.EmptyState()
	pair.Direct.Entries = []customsites.Entry{{ID: "direct", Match: customsites.MatchFull, Pattern: "priority.test.invalid", Sequence: 1, AddedAt: "2026-08-29T00:00:00Z"}}
	rules := mihomoapi.Response{JSON: map[string]any{"rules": []any{
		map[string]any{"type": "DomainSuffix", "payload": "priority.test.invalid", "proxy": customsites.DirectPolicyGroup},
	}}}
	staleProxies := mihomoapi.Response{JSON: map[string]any{"proxies": map[string]any{}}}
	loadedProxies := mihomoapi.Response{JSON: map[string]any{"proxies": map[string]any{
		customsites.ProxyPolicyGroup:  map[string]any{},
		customsites.DirectPolicyGroup: map[string]any{},
		customsites.RejectPolicyGroup: map[string]any{"all": []any{"REJECT"}, "now": "REJECT"},
	}}}
	proxyReads := 0
	request := func(_ context.Context, opts mihomoapi.RequestOptions) (mihomoapi.Response, error) {
		switch opts.Path {
		case "/rules":
			return rules, nil
		case "/proxies":
			proxyReads++
			if proxyReads == 1 {
				return staleProxies, nil
			}
			return loadedProxies, nil
		default:
			return mihomoapi.Response{}, fmt.Errorf("unexpected path %q", opts.Path)
		}
	}
	if _, err := customsitesapply.WaitForRuntimeReadBack(context.Background(), pair, request, 100*time.Millisecond, time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if proxyReads != 2 {
		t.Fatalf("proxy reads = %d, want 2", proxyReads)
	}
}

func TestWaitForCustomSitesRuntimeReadBackFailsWhenStateNeverConverges(t *testing.T) {
	pair := customsites.EmptyState()
	pair.Direct.Entries = []customsites.Entry{{ID: "direct", Match: customsites.MatchFull, Pattern: "priority.test.invalid", Sequence: 1, AddedAt: "2026-08-29T00:00:00Z"}}
	request := func(_ context.Context, opts mihomoapi.RequestOptions) (mihomoapi.Response, error) {
		if opts.Path == "/rules" {
			return mihomoapi.Response{JSON: map[string]any{"rules": []any{}}}, nil
		}
		return mihomoapi.Response{JSON: map[string]any{"proxies": map[string]any{}}}, nil
	}
	_, err := customsitesapply.WaitForRuntimeReadBack(context.Background(), pair, request, 5*time.Millisecond, time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "did not converge") || !strings.Contains(err.Error(), "missing reserved policy group") {
		t.Fatalf("error = %v, want bounded semantic read-back failure", err)
	}
}

func TestRunRuntimeStatusUsesDetectedWorkDir(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("runtime process-name discovery requires procfs")
	}
	installDir := t.TempDir()
	wrongDir := t.TempDir()
	t.Setenv("LOCALCLASH_WORKDIR", installDir)
	t.Chdir(wrongDir)

	workDir := filepath.Join(installDir, ".runtime", "mihomo")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(workDir, "config.yaml")
	if err := os.MkdirAll(filepath.Dir(config), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config, []byte("external-controller: 127.0.0.1:9090\nexternal-ui: ui/zashboard\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	core := filepath.Join(installDir, "bin", "linux-"+runtime.GOARCH, "lc-mihomo-meta")
	cmd := startFakeRuntime(t, core, workDir, config)

	output := captureStdout(t, func() error {
		return run([]string{"runtime", "status", "--json"})
	})
	var result struct {
		OK     bool `json:"ok"`
		Status struct {
			Running    bool   `json:"running"`
			PID        int    `json:"pid"`
			RuntimeDir string `json:"runtime_dir"`
			Config     string `json:"config"`
		} `json:"status"`
	}
	if err := json.Unmarshal([]byte(output), &result); err != nil {
		t.Fatalf("status JSON = %q, error = %v", output, err)
	}
	if !result.OK || !result.Status.Running || result.Status.PID != cmd.Process.Pid {
		t.Fatalf("status result = %+v, want detected runtime", result)
	}
	if result.Status.RuntimeDir != workDir || result.Status.Config != config {
		t.Fatalf("status paths = runtime %q config %q, want detected workdir", result.Status.RuntimeDir, result.Status.Config)
	}
	if _, err := os.Stat(filepath.Join(wrongDir, ".runtime")); !os.IsNotExist(err) {
		t.Fatalf("runtime status should not create state under wrong cwd, err=%v", err)
	}
}

func TestRunProductStatusPrintsJSONEnvelope(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	output := captureStdout(t, func() error {
		return run([]string{"status", "--json"})
	})
	var result struct {
		OK      bool           `json:"ok"`
		Changed bool           `json:"changed"`
		Status  map[string]any `json:"status"`
	}
	if err := json.Unmarshal([]byte(output), &result); err != nil {
		t.Fatalf("product status JSON = %q, error = %v", output, err)
	}
	if !result.OK || result.Changed || result.Status["runtime"] == nil || result.Status["components"] == nil {
		t.Fatalf("product status result = %+v, want product status envelope", result)
	}
}

func TestRunProductRuntimeFactsUsesGeneratedConfig(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("LOCALCLASH_WORKDIR", dir)
	t.Chdir(dir)
	writeMainTestFile(t, filepath.Join(dir, "localclash-runtime.json"), `{"version":2,"mode":"router","core":"meta"}`)
	writeMainTestFile(t, filepath.Join(dir, ".runtime", "mihomo", "config.yaml"), `redir-port: 17892
tproxy-port: 17895
ipv6: true
external-controller: 127.0.0.1:19090
dns:
  listen: 0.0.0.0:17874
tun:
  enable: true
  device: lc-test-tun
  auto-route: false
  auto-redirect: false
`)

	output := captureStdout(t, func() error {
		return run([]string{"runtime", "facts", "--json"})
	})
	var result struct {
		OK     bool `json:"ok"`
		Status struct {
			SchemaVersion  int    `json:"schema_version"`
			ProfileMode    string `json:"profile_mode"`
			RuntimeRunning bool   `json:"runtime_running"`
			DNSPort        int    `json:"dns_port"`
			RedirPort      int    `json:"redir_port"`
			TProxyPort     int    `json:"tproxy_port"`
			TunDevice      string `json:"tun_device"`
			ConfigSHA256   string `json:"config_sha256"`
		} `json:"status"`
	}
	if err := json.Unmarshal([]byte(output), &result); err != nil {
		t.Fatalf("runtime facts JSON = %q, error = %v", output, err)
	}
	if !result.OK || result.Status.SchemaVersion != 1 || result.Status.ProfileMode != "router" || result.Status.RuntimeRunning {
		t.Fatalf("runtime facts identity = %+v", result)
	}
	if result.Status.DNSPort != 17874 || result.Status.RedirPort != 17892 || result.Status.TProxyPort != 17895 || result.Status.TunDevice != "lc-test-tun" || result.Status.ConfigSHA256 == "" {
		t.Fatalf("runtime facts network = %+v", result.Status)
	}
}

func TestRunProductResetFullDryRunPrintsJSONEnvelope(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "localclash")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	t.Setenv("LOCALCLASH_WORKDIR", dir)
	writeMainTestFile(t, "localclash-intent.json", "version: 1\n")
	expected, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}

	output := captureStdout(t, func() error {
		return run([]string{"reset", "--full", "--dry-run", "--json"})
	})
	var result struct {
		OK      bool `json:"ok"`
		Changed bool `json:"changed"`
		Status  struct {
			Full    bool `json:"full"`
			DryRun  bool `json:"dry_run"`
			Deleted []struct {
				Path string `json:"path"`
			} `json:"deleted"`
		} `json:"status"`
	}
	if err := json.Unmarshal([]byte(output), &result); err != nil {
		t.Fatalf("product reset JSON = %q, error = %v", output, err)
	}
	if !result.OK || result.Changed || !result.Status.Full || !result.Status.DryRun || len(result.Status.Deleted) != 1 || result.Status.Deleted[0].Path != expected {
		t.Fatalf("product reset result = %+v, want full dry-run envelope for %s", result, expected)
	}
	if _, err := os.Stat(filepath.Join(dir, "localclash-intent.json")); err != nil {
		t.Fatalf("dry-run should keep localclash-intent.json: %v", err)
	}
}

func TestRunProductConfigRenderUsesDurableLocalClashIntent(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	writeMainTestFile(t, "subscription.gob", `proxies:
  - name: "HK 01"
    type: ss
    server: example.com
    port: 443
    cipher: none
    password: test
`)
	writeMainTestFile(t, "localclash-intent.json", `version: 1
policy_template: localclash-default
proxy_groups:
  AI:
    mode: auto
    match:
      type: name_regex
      pattern: ".*"
      min: 1
custom_rules:
  - id: ai_test
    target: AI
    rules:
      - type: DOMAIN
        value: example.ai
`)
	writeMainTestPackIndex(t, filepath.Join(".runtime", "rules", "packs"))

	output := captureStdout(t, func() error {
		return run([]string{"config", "render", "--json"})
	})
	var result struct {
		OK     bool `json:"ok"`
		Status struct {
			Source    string `json:"source"`
			Selection string `json:"selection"`
		} `json:"status"`
	}
	if err := json.Unmarshal([]byte(output), &result); err != nil {
		t.Fatalf("config render JSON = %q, error = %v", output, err)
	}
	if !result.OK || result.Status.Source != "compiled_intent" || result.Status.Selection != "localclash-packs.gob" {
		t.Fatalf("config render result = %+v, want compiled intent with derived selection", result)
	}
	generated, err := os.ReadFile(filepath.Join(".runtime", "mihomo", "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(generated)
	if !strings.Contains(text, "name: AI") || !strings.Contains(text, "DOMAIN,example.ai,AI") {
		t.Fatalf("generated config did not consume localclash-intent.json intent:\n%s", text)
	}
	if _, err := os.Stat("localclash-packs.gob"); err != nil {
		t.Fatalf("derived localclash-packs.gob missing: %v", err)
	}
}

func TestRunProductConfigRenderUsesQualifiedCapabilitySnapshot(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	if _, err := runtimeprofile.Configure(filepath.Join(dir, runtimeprofile.DefaultPath), "", runtimeprofile.CoreSmart); err != nil {
		t.Fatal(err)
	}
	if err := runtimeprofile.SetPoolsEnabled(filepath.Join(dir, runtimeprofile.DefaultPath), true); err != nil {
		t.Fatal(err)
	}

	writeMainTestFile(t, "subscription.gob", `proxies:
  - name: "US 01"
    type: ss
    server: example.com
    port: 443
    cipher: none
    password: test
`)
	writeMainTestFile(t, "localclash-intent.json", `version: 4
proxy_groups:
  Auto:
    mode: auto
    match:
      type: name_regex
      pattern: .*
      min: 1
  ChatGPT-available:
    mode: auto
    capability: openai.chatgpt.oauth_statsig.v1
    optional: true
custom_rules:
  - id: chatgpt_test
    target: ChatGPT-available
    rules:
      - type: domain_suffix
        value: openai.com
`)
	writeMainTestFile(t, filepath.Join(".runtime", "capabilities", "chatgpt-available.json"), `{
  "version": 8,
  "profile": "openai.chatgpt.oauth_statsig.v1",
  "updated_at": "2026-08-15T00:00:00Z",
  "qualified": ["US 01"],
	  "nodes": {}
	}`)
	writeMainTestPackIndex(t, filepath.Join(".runtime", "rules", "packs"))

	output := captureStdout(t, func() error {
		return run([]string{"config", "render", "--json"})
	})
	var result struct {
		OK bool `json:"ok"`
	}
	if err := json.Unmarshal([]byte(output), &result); err != nil {
		t.Fatalf("config render JSON = %q, error = %v", output, err)
	}
	if !result.OK {
		t.Fatalf("config render result = %+v, want qualified capability snapshot to resolve", result)
	}
	generated, err := os.ReadFile(filepath.Join(".runtime", "mihomo", "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if text := string(generated); !strings.Contains(text, "name: ChatGPT-available") || !strings.Contains(text, "localclash-qualified-chatgpt") {
		t.Fatalf("generated config did not consume qualified capability snapshot:\n%s", text)
	}
}

func TestRunProductPoolsCanDisableWithRetiredYouTubeSelection(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("LOCALCLASH_WORKDIR", dir)
	profilePath := filepath.Join(dir, runtimeprofile.DefaultPath)
	if _, err := runtimeprofile.Configure(profilePath, "", runtimeprofile.CoreSmart); err != nil {
		t.Fatal(err)
	}
	if err := runtimeprofile.SetPoolOptions(profilePath, true, true); err != nil {
		t.Fatal(err)
	}
	writeMainExecutableCore(t, filepath.Join(dir, runtimeprofile.SmartCorePath), "Mihomo retired-pool fixture")
	writeMainTestFile(t, filepath.Join(dir, "subscription.gob"), `proxies:
  - name: US 01
    type: ss
    server: us.example
    port: 443
    cipher: aes-128-gcm
    password: secret
`)
	writeMainTestPackIndex(t, filepath.Join(dir, ".runtime", "rules", "packs"))
	if err := rules.WriteSelection(filepath.Join(dir, "localclash-packs.gob"), rules.Selection{
		Version: 1, RequiredTargets: []string{"YouTube"},
		ProxyGroups: map[string]rules.ProxyGroup{
			"Auto": {Auto: true, PoolCapability: poolcontract.RetiredAutoCapability},
			"Bulk": {Auto: true, Optional: true, PoolCapability: poolcontract.RetiredYouTubeBulkCapability},
		},
		PolicyGroups: map[string]rules.PolicyGroup{
			"YouTube": {Manual: true, Exits: []string{"Auto", "Bulk", "DIRECT"}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	output := captureStdout(t, func() error {
		return run([]string{"config", "pools", "--enabled", "false", "--json"})
	})
	var result struct {
		OK     bool             `json:"ok"`
		Status poolConfigStatus `json:"status"`
	}
	if err := json.Unmarshal([]byte(output), &result); err != nil || !result.OK || result.Status.Enabled {
		t.Fatalf("disable after an upgrade rollback = %s, error=%v", output, err)
	}
	data, err := os.ReadFile(filepath.Join(dir, ".runtime", "mihomo", "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var rendered struct {
		Groups []struct {
			Name    string   `yaml:"name"`
			Proxies []string `yaml:"proxies"`
		} `yaml:"proxy-groups"`
		Rules []string `yaml:"rules"`
	}
	if err := yaml.Unmarshal(data, &rendered); err != nil {
		t.Fatal(err)
	}
	foundYouTube := false
	for _, group := range rendered.Groups {
		if group.Name == "Bulk" {
			t.Fatal("pool disable retained the retired group")
		}
		if group.Name == "YouTube" {
			foundYouTube = slices.Equal(group.Proxies, []string{"Auto", "DIRECT"})
		}
	}
	if !foundYouTube || !slices.Contains(rendered.Rules, "MATCH,DIRECT") {
		t.Fatal("pool disable did not preserve the service choices and DIRECT fallback")
	}
	profile, _, err := runtimeprofile.Load(profilePath)
	if err != nil || !profile.PoolsDisabled || !profile.EnhancedFilter {
		t.Fatalf("saved pool settings = %+v, error=%v", profile, err)
	}
}

func TestRunProductPoolsEnhancedFilterDoesNotPrepareOrReloadPools(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("LOCALCLASH_WORKDIR", dir)
	profilePath := filepath.Join(dir, runtimeprofile.DefaultPath)
	if _, err := runtimeprofile.Configure(profilePath, "", runtimeprofile.CoreSmart); err != nil {
		t.Fatal(err)
	}
	if err := runtimeprofile.SetPoolOptions(profilePath, true, false); err != nil {
		t.Fatal(err)
	}
	// Changing only the scheduler's enhanced checks needs no subscriptions,
	// core, provider qualification or configuration reload.
	for _, changed := range []bool{true, false} {
		output := captureStdout(t, func() error {
			return run([]string{"config", "pools", "--enhanced-filter", "true", "--json"})
		})
		var result struct {
			OK      bool             `json:"ok"`
			Changed bool             `json:"changed"`
			Status  poolConfigStatus `json:"status"`
		}
		if err := json.Unmarshal([]byte(output), &result); err != nil || !result.OK || result.Changed != changed ||
			!result.Status.Enabled || !result.Status.EnhancedFilter || result.Status.Reloaded {
			t.Fatalf("enhanced-only pool setting = %s, error=%v", output, err)
		}
		profile, _, err := runtimeprofile.Load(profilePath)
		if err != nil || profile.PoolsDisabled || !profile.EnhancedFilter {
			t.Fatalf("saved pool options = %+v, error=%v", profile, err)
		}
	}
}

func TestRunProductSubscriptionRefreshBuildsCapabilityForFollowingRender(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("LOCALCLASH_WORKDIR", dir)
	profilePath := filepath.Join(dir, runtimeprofile.DefaultPath)
	if _, err := runtimeprofile.Configure(profilePath, "", runtimeprofile.CoreSmart); err != nil {
		t.Fatal(err)
	}
	output := captureStdout(t, func() error { return run([]string{"config", "pools", "--json"}) })
	var poolReadback struct {
		OK     bool              `json:"ok"`
		Status *poolConfigStatus `json:"status"`
	}
	if err := json.Unmarshal([]byte(output), &poolReadback); err != nil || !poolReadback.OK || poolReadback.Status == nil || poolReadback.Status.Enabled {
		t.Fatalf("default pool status = %s, error = %v", output, err)
	}
	captureStdout(t, func() error { return run([]string{"config", "pools", "--enabled", "true", "--json"}) })

	subscriptionServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`proxies:
  - name: US 01
    type: ss
    server: us.example.com
    port: 443
    cipher: aes-128-gcm
    password: secret
`))
	}))
	t.Cleanup(subscriptionServer.Close)
	replace := true
	if _, err := subscriptions.Configure(subscriptions.ConfigureOptions{
		ConfigPath: filepath.Join(dir, "localclash-subscriptions.json"),
		Sources:    []subscriptions.Source{{URL: subscriptionServer.URL + "/sub", DisplayName: "01"}},
		Replace:    &replace,
	}); err != nil {
		t.Fatal(err)
	}
	writeMainTestFile(t, filepath.Join(dir, "localclash-intent.json"), `version: 4
proxy_groups:
  Auto:
    mode: auto
    match:
      type: name_regex
      pattern: .*
      min: 1
  ChatGPT-available:
    mode: auto
    capability: openai.chatgpt.oauth_statsig.v1
    optional: true
custom_rules:
  - id: chatgpt_test
    target: ChatGPT-available
    rules:
      - type: domain_suffix
        value: openai.com
`)
	writeMainTestPackIndex(t, filepath.Join(dir, ".runtime", "rules", "packs"))

	previousPrepare := preparePoolWorker
	t.Cleanup(func() { preparePoolWorker = previousPrepare })
	prepareCalled := false
	preparePoolWorker = func(_ context.Context, opts poollaunch.Options, config localconfig.Config, doc map[string]any) ([]capability.Result, error) {
		prepareCalled = true
		input, err := poolcontract.FromSubscription(doc)
		if err != nil || len(input.Proxies) != 1 || input.Proxies[0]["name"] != "US 01" {
			t.Fatalf("worker input = %+v, error = %v", input, err)
		}
		if opts.Workspace != dir || opts.Runtime != filepath.Join(dir, ".runtime", "mihomo") {
			t.Fatalf("pool worker paths = %+v", opts)
		}
		if config.ProxyGroups["ChatGPT-available"].Capability != poolcontract.ChatGPTCapability {
			t.Fatalf("pool worker did not receive ChatGPT configuration: %+v", config.ProxyGroups)
		}
		return []capability.Result{{Profile: poolcontract.ChatGPTCapability, Qualified: []string{"US 01"}, QualifiedCount: 1}}, nil
	}

	refreshOutput := captureStdout(t, func() error {
		return run([]string{"subscription", "refresh", "--json"})
	})
	if !prepareCalled {
		t.Fatal("subscription refresh did not rebuild the configured capability")
	}
	var refreshResult struct {
		OK     bool `json:"ok"`
		Status struct {
			Capabilities []capability.Result `json:"capabilities"`
		} `json:"status"`
	}
	if err := json.Unmarshal([]byte(refreshOutput), &refreshResult); err != nil {
		t.Fatalf("subscription refresh JSON = %q, error = %v", refreshOutput, err)
	}
	if !refreshResult.OK || len(refreshResult.Status.Capabilities) != 1 || refreshResult.Status.Capabilities[0].QualifiedCount != 1 {
		t.Fatalf("subscription refresh result = %+v, want qualified capability evidence", refreshResult)
	}

	renderOutput := captureStdout(t, func() error {
		return run([]string{"config", "render", "--json"})
	})
	var renderResult struct {
		OK bool `json:"ok"`
	}
	if err := json.Unmarshal([]byte(renderOutput), &renderResult); err != nil {
		t.Fatalf("config render JSON = %q, error = %v", renderOutput, err)
	}
	if !renderResult.OK {
		t.Fatalf("config render result = %+v, want provider-backed render", renderResult)
	}
	generated, err := os.ReadFile(filepath.Join(dir, ".runtime", "mihomo", "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if text := string(generated); !strings.Contains(text, "name: ChatGPT-available") || !strings.Contains(text, "US 01") {
		t.Fatalf("one-click render did not consume refreshed capability:\n%s", text)
	}

	prepareCalled = false
	t.Run("Meta skips qualification with the Smart preference enabled", func(t *testing.T) {
		if _, err := runtimeprofile.Configure(profilePath, "", runtimeprofile.CoreMeta); err != nil {
			t.Fatal(err)
		}
		phase := filepath.Join(dir, "update-phase")
		t.Setenv("LOCALCLASH_UPDATE_PHASE_FILE", phase)
		captureStdout(t, func() error { return run([]string{"subscription", "refresh", "--json"}) })
		if _, err := os.Stat(phase); !os.IsNotExist(err) || prepareCalled {
			t.Fatal("Meta started or reported the pool phase")
		}
	})

	core := filepath.Join(dir, runtimeprofile.SmartCorePath)
	writeMainExecutableCore(t, core, "Mihomo Meta fixture")
	// Older Core versions saved enabled pools by omitting the setting.
	writeMainTestFile(t, profilePath, `{"version":2,"mode":"normal","core":"smart"}`)
	if _, err := captureStdoutAllowError(t, func() error {
		return run([]string{"config", "pools", "--enabled", "false", "--json"})
	}); err != nil {
		t.Fatal(err)
	}
	captureStdout(t, func() error { return run([]string{"subscription", "refresh", "--json"}) })
	if prepareCalled {
		t.Fatal("disabled pools still invoked the worker on subscription refresh")
	}
	disabled, err := os.ReadFile(filepath.Join(dir, ".runtime", "mihomo", "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if text := string(disabled); !strings.Contains(text, poolcontract.DisabledKey+": true") || strings.Contains(text, "localclash-qualified-chatgpt") {
		t.Fatalf("capability toggle did not apply the disabled configuration:\n%s", text)
	}
}

func TestRunProductSubscriptionRefreshRebuildsTemplateOwnedGroupsBeforeCapabilities(t *testing.T) {
	dir := t.TempDir()
	runtimeRoot := filepath.Join(dir, ".runtime")
	state := appinit.RuntimeState{Paths: appinit.RuntimePaths{
		WorkspaceRoot: dir, RuntimeRoot: runtimeRoot,
		SubscriptionConfig:  filepath.Join(dir, "localclash-subscriptions.json"),
		SubscriptionRuntime: filepath.Join(runtimeRoot, "subscriptions"),
		SubscriptionPath:    filepath.Join(dir, "subscription.gob"),
		CorePath:            filepath.Join(dir, "mihomo"),
		RuntimeProfilePath:  filepath.Join(dir, runtimeprofile.DefaultPath),
	}}
	if _, err := runtimeprofile.Configure(state.Paths.RuntimeProfilePath, "", runtimeprofile.CoreSmart); err != nil {
		t.Fatal(err)
	}
	if err := runtimeprofile.SetPoolsEnabled(state.Paths.RuntimeProfilePath, true); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("proxies:\n  - name: US 01\n    type: ss\n    server: us.example\n    port: 443\n    cipher: aes-128-gcm\n    password: secret\n"))
	}))
	t.Cleanup(server.Close)
	replace := true
	if _, err := subscriptions.Configure(subscriptions.ConfigureOptions{
		ConfigPath: state.Paths.SubscriptionConfig,
		Sources:    []subscriptions.Source{{URL: server.URL + "/sub", DisplayName: "01"}},
		Replace:    &replace,
	}); err != nil {
		t.Fatal(err)
	}
	writeMainTestFile(t, filepath.Join(dir, "policy-templates", "localclash-default.json"), `{
  "id":"localclash-default","name":"Default","description":"Current default.",
  "config":{"version":4,"policy_template":"localclash-default","proxy_groups":{
    "ChatGPT-current":{"mode":"auto","capability":"openai.chatgpt.oauth_statsig.v1","optional":true}
  }}
}`)
	writeMainTestFile(t, filepath.Join(dir, configpatch.RegistryDirName, "default.old_old.json"), `{
  "version":1,"patch_id":"default.old","title":"Old","source":"policy_template",
  "source_ref":"old.json","status":"enabled","order_id":"0200.000000","overlay":{"proxy_groups":[
    {"id":"ChatGPT-old","mode":"auto","capability":"openai.chatgpt.statsig.v1","optional":true},
    {"id":"📦 大流量优选","mode":"auto","capability":"youtube.sustained-download.v1","optional":true}
  ]}
}`)
	writeMainTestFile(t, filepath.Join(dir, "localclash-intent.json"), `{
  "version":4,"policy_template":"localclash-default","proxy_groups":{
    "ChatGPT-old":{"mode":"auto","capability":"openai.chatgpt.statsig.v1","optional":true},
    "📦 大流量优选":{"mode":"auto","capability":"youtube.sustained-download.v1","optional":true}
  }
}`)

	previousPrepare := preparePoolWorker
	t.Cleanup(func() { preparePoolWorker = previousPrepare })
	preparePoolWorker = func(_ context.Context, _ poollaunch.Options, config localconfig.Config, _ map[string]any) ([]capability.Result, error) {
		if got := config.ProxyGroups["ChatGPT-current"].Capability; got != poolcontract.ChatGPTCapability {
			t.Fatalf("worker received stale template groups: %+v", config.ProxyGroups)
		}
		if _, exists := config.ProxyGroups["📦 大流量优选"]; exists {
			t.Fatal("subscription refresh sent the retired throughput pool to the worker")
		}
		return nil, nil
	}

	if _, err := captureStdoutAllowError(t, func() error {
		return runProductSubscription([]string{"refresh", "--json"}, state)
	}); err != nil {
		t.Fatal(err)
	}
	config, err := localconfig.Load(filepath.Join(dir, "localclash-intent.json"))
	if err != nil {
		t.Fatal(err)
	}
	if _, exists := config.ProxyGroups["ChatGPT-old"]; exists {
		t.Fatalf("old template-owned group survived refresh: %+v", config.ProxyGroups)
	}
	if _, exists := config.ProxyGroups["📦 大流量优选"]; exists {
		t.Fatal("retired throughput pool survived template synchronization")
	}
	if got := config.ProxyGroups["ChatGPT-current"].Capability; got != poolcontract.ChatGPTCapability {
		t.Fatalf("current capability = %q", got)
	}
}

func TestRunProductSubscriptionSetRejectsRemovedG204Option(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("LOCALCLASH_WORKDIR", dir)
	input := filepath.Join(dir, "subscription-input.json")
	writeMainTestFile(t, input, `{"version":1,"uris":["https://example.com/sub"],"g204_filter_enabled":true}`)

	_, err := captureStdoutAllowError(t, func() error {
		return run([]string{"subscription", "set", "--input", input, "--json"})
	})
	if err == nil || !strings.Contains(err.Error(), "unknown field \"g204_filter_enabled\"") {
		t.Fatalf("removed option error = %v, want explicit unknown-field failure", err)
	}
}

func TestRunProductConfigRenderUsesEnvWorkspaceFromNeutralCwd(t *testing.T) {
	installDir := t.TempDir()
	wrongDir := t.TempDir()
	t.Setenv("LOCALCLASH_WORKDIR", installDir)
	t.Chdir(wrongDir)

	writeMainTestFile(t, filepath.Join(installDir, "subscription.gob"), `proxies:
  - name: "HK 01"
    type: ss
    server: example.com
    port: 443
    cipher: none
    password: test
`)
	writeMainTestFile(t, filepath.Join(installDir, "localclash-intent.json"), `version: 1
policy_template: localclash-default
proxy_groups:
  AI:
    mode: auto
    match:
      type: name_regex
      pattern: ".*"
      min: 1
`)
	writeMainTestPackIndex(t, filepath.Join(installDir, ".runtime", "rules", "packs"))

	output := captureStdout(t, func() error {
		return run([]string{"config", "render", "--json"})
	})
	var result struct {
		OK     bool `json:"ok"`
		Status struct {
			Selection string `json:"selection"`
			Output    string `json:"output"`
		} `json:"status"`
	}
	if err := json.Unmarshal([]byte(output), &result); err != nil {
		t.Fatalf("config render JSON = %q, error = %v", output, err)
	}
	if !result.OK || result.Status.Selection != filepath.Join(installDir, "localclash-packs.gob") || result.Status.Output != filepath.Join(installDir, ".runtime", "mihomo", "config.yaml") {
		t.Fatalf("config render result = %+v, want paths under %s", result, installDir)
	}
	if _, err := os.Stat(filepath.Join(installDir, ".runtime", "mihomo", "config.yaml")); err != nil {
		t.Fatalf("generated config should be written under workspace: %v", err)
	}
	if _, err := os.Stat(filepath.Join(wrongDir, "generated", "mihomo.yaml")); !os.IsNotExist(err) {
		t.Fatalf("generated config should not be written under cwd, err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(wrongDir, "localclash-packs.gob")); !os.IsNotExist(err) {
		t.Fatalf("selection should not be written under cwd, err=%v", err)
	}
}

func TestRunProductConfigApplyTemplateWritesV2RuntimeWithoutUserProfile(t *testing.T) {
	dir := t.TempDir()
	wrongDir := t.TempDir()
	t.Setenv("LOCALCLASH_WORKDIR", dir)
	t.Chdir(wrongDir)
	writeMainExecutableCore(t, filepath.Join(dir, runtimeprofile.MetaCorePath), "Mihomo template fixture")
	writeMainTestFile(t, filepath.Join(dir, "policy-templates", "localclash-default.json"), `{
  "id": "localclash-default",
  "name": "Test Default",
  "description": "Test default template.",
  "config": {
    "version": 3,
    "policy_template": "localclash-default",
    "proxy_groups": {},
    "packs": []
  }
}`)
	input := filepath.Join(dir, "template-input.json")
	writeMainTestFile(t, input, `{
  "version": 1,
  "template": "localclash-default",
  "runtime_profile": "router",
  "core": "meta",
  "allow_overwrite_modified": false
}`)

	output := captureStdout(t, func() error {
		return run([]string{"config", "apply-template", "--input", input, "--json"})
	})
	var result struct {
		OK bool `json:"ok"`
	}
	if err := json.Unmarshal([]byte(output), &result); err != nil {
		t.Fatalf("config apply-template JSON = %q, error = %v", output, err)
	}
	if !result.OK {
		t.Fatalf("config apply-template result = %+v, want ok", result)
	}
	if _, err := os.Stat(filepath.Join(dir, "localclash-intent.json")); err != nil {
		t.Fatalf("localclash-intent.json should be written: %v", err)
	}
	if _, err := os.Stat(filepath.Join(wrongDir, "localclash-intent.json")); !os.IsNotExist(err) {
		t.Fatalf("localclash-intent.json should not be written under cwd, err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "localclash-user.json")); !os.IsNotExist(err) {
		t.Fatalf("localclash-user.json should not be created by default bootstrap path, err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "profiles")); !os.IsNotExist(err) {
		t.Fatalf("profiles working directory should not be created, err=%v", err)
	}
	runtimeData, err := os.ReadFile(filepath.Join(dir, "localclash-runtime.json"))
	if err != nil {
		t.Fatal(err)
	}
	var runtimeFile struct {
		Version int    `json:"version"`
		Mode    string `json:"mode"`
		Core    string `json:"core"`
	}
	if err := json.Unmarshal(runtimeData, &runtimeFile); err != nil {
		t.Fatal(err)
	}
	if runtimeFile.Version != 2 || runtimeFile.Mode != runtimeprofile.ModeRouter || runtimeFile.Core != runtimeprofile.CoreMeta {
		t.Fatalf("runtime file = %+v, want v2 router/meta", runtimeFile)
	}
}

func TestApplyTemplateTransactionRestoresPriorIntentAndRegistryWhenCapabilityRefreshFails(t *testing.T) {
	dir := t.TempDir()
	runtimeRoot := filepath.Join(dir, ".runtime")
	state := appinit.RuntimeState{Paths: appinit.RuntimePaths{
		WorkspaceRoot:       dir,
		RuntimeRoot:         runtimeRoot,
		RulesCacheDir:       filepath.Join(runtimeRoot, "rules", "packs"),
		GeneratedConfig:     filepath.Join(runtimeRoot, "mihomo", "config.yaml"),
		SubscriptionConfig:  filepath.Join(dir, "localclash-subscriptions.json"),
		SubscriptionPath:    filepath.Join(dir, "subscription.gob"),
		SubscriptionRuntime: filepath.Join(runtimeRoot, "subscriptions"),
		MihomoRuntimeDir:    filepath.Join(runtimeRoot, "mihomo"),
		CorePath:            filepath.Join(dir, "bin", "lc-mihomo-smart"),
		PacksSelectionPath:  filepath.Join(dir, "localclash-packs.gob"),
		RuntimeProfilePath:  filepath.Join(dir, "localclash-runtime.json"),
	}}
	writeMainExecutableCore(t, filepath.Join(dir, runtimeprofile.SmartCorePath), "Mihomo template fixture")
	if _, err := runtimeprofile.Configure(state.Paths.RuntimeProfilePath, "", runtimeprofile.CoreSmart); err != nil {
		t.Fatal(err)
	}
	if err := runtimeprofile.SetPoolsEnabled(state.Paths.RuntimeProfilePath, true); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`proxies:
  - name: healthy
    type: ss
    server: healthy.example
    port: 443
    cipher: aes-128-gcm
    password: secret
`))
	}))
	t.Cleanup(server.Close)
	replace := true
	if _, err := subscriptions.Configure(subscriptions.ConfigureOptions{
		ConfigPath: state.Paths.SubscriptionConfig,
		Sources:    []subscriptions.Source{{URL: server.URL + "/sub", DisplayName: "01"}},
		Replace:    &replace,
	}); err != nil {
		t.Fatal(err)
	}
	writeMainTestFile(t, filepath.Join(dir, "policy-templates", "localclash-default.json"), `{
  "id": "localclash-default",
  "name": "Test Default",
  "description": "Test default template.",
  "config": {
    "version": 4,
    "policy_template": "localclash-default",
    "proxy_groups": {
      "Auto": {"mode": "auto", "match": {"type": "name_regex", "pattern": ".*", "min": 1}},
      "ChatGPT-available": {"mode": "auto", "capability": "openai.chatgpt.oauth_statsig.v1", "optional": true}
    },
    "policy_groups": {
      "DNSProxy": {"mode": "manual", "exits": ["Auto"]}
    },
    "packs": []
  }
}`)
	oldIntent := `{"version":4,"policy_template":"old","proxy_groups":{},"packs":[]}`
	oldPatch := `{"sentinel":"old-registry"}`
	intentPath := filepath.Join(dir, "localclash-intent.json")
	patchPath := filepath.Join(dir, configpatch.RegistryDirName, "old.json")
	writeMainTestFile(t, intentPath, oldIntent)
	writeMainTestFile(t, patchPath, oldPatch)
	oldIntentBytes, err := os.ReadFile(intentPath)
	if err != nil {
		t.Fatal(err)
	}
	oldPatchBytes, err := os.ReadFile(patchPath)
	if err != nil {
		t.Fatal(err)
	}

	previousPrepare := preparePoolWorker
	t.Cleanup(func() { preparePoolWorker = previousPrepare })
	preparePoolWorker = func(context.Context, poollaunch.Options, localconfig.Config, map[string]any) ([]capability.Result, error) {
		return nil, errors.New("ChatGPT probe blocked")
	}

	_, _, err = applyTemplateInput(context.Background(), configInput{
		Version:                1,
		Template:               policytemplate.TemplateLocalClashDefault,
		RuntimeProfile:         runtimeprofile.ModeRouter,
		Core:                   runtimeprofile.CoreSmart,
		AllowOverwriteModified: true,
		ResetPatches:           true,
		RefreshSubscription:    true,
	}, state)
	if err == nil || !strings.Contains(err.Error(), "prior state was restored") || !strings.Contains(err.Error(), "ChatGPT probe blocked") {
		t.Fatalf("error = %v", err)
	}
	if data, readErr := os.ReadFile(intentPath); readErr != nil || string(data) != string(oldIntentBytes) {
		t.Fatalf("intent after rollback = %q err=%v", data, readErr)
	}
	if data, readErr := os.ReadFile(patchPath); readErr != nil || string(data) != string(oldPatchBytes) {
		t.Fatalf("registry after rollback = %q err=%v", data, readErr)
	}
	if _, statErr := os.Stat(filepath.Join(dir, configpatch.RegistryDirName, "00-localclash-default.json")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("new policy patch survived rollback: %v", statErr)
	}
}

func TestApplyTemplateTransactionMigratesOldIntentWithoutG204Material(t *testing.T) {
	testutil.OpenWrtLAN(t, testutil.LANStatus)
	var unavailable atomic.Bool
	dir := t.TempDir()
	runtimeRoot := filepath.Join(dir, ".runtime")
	state := appinit.RuntimeState{Paths: appinit.RuntimePaths{
		WorkspaceRoot:       dir,
		RuntimeRoot:         runtimeRoot,
		RulesCacheDir:       filepath.Join(runtimeRoot, "rules", "packs"),
		GeneratedConfig:     filepath.Join(runtimeRoot, "mihomo", "config.yaml"),
		SubscriptionConfig:  filepath.Join(dir, "localclash-subscriptions.json"),
		SubscriptionPath:    filepath.Join(dir, "subscription.gob"),
		SubscriptionRuntime: filepath.Join(runtimeRoot, "subscriptions"),
		MihomoRuntimeDir:    filepath.Join(runtimeRoot, "mihomo"),
		CorePath:            filepath.Join(dir, "bin", runtime.GOOS+"-"+runtime.GOARCH, "lc-mihomo-meta"),
		PacksSelectionPath:  filepath.Join(dir, "localclash-packs.gob"),
		RuntimeProfilePath:  filepath.Join(dir, "localclash-runtime.json"),
	}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if unavailable.Load() {
			w.WriteHeader(522)
			return
		}
		_, _ = w.Write([]byte(`proxies:
  - name: healthy
    type: ss
    server: 192.0.2.10
    port: 443
    cipher: aes-128-gcm
    password: secret
`))
	}))
	t.Cleanup(server.Close)
	replace := true
	if _, err := subscriptions.Configure(subscriptions.ConfigureOptions{
		ConfigPath: state.Paths.SubscriptionConfig,
		Sources:    []subscriptions.Source{{URL: server.URL + "/sub", DisplayName: "01"}},
		Replace:    &replace,
	}); err != nil {
		t.Fatal(err)
	}
	writeMainTestFile(t, filepath.Join(dir, "policy-templates", "localclash-default.json"), `{
  "id": "localclash-default",
  "name": "Test Default",
  "description": "Test default template.",
  "config": {
    "version": 4,
    "policy_template": "localclash-default",
    "proxy_groups": {
      "Auto": {"mode": "auto", "match": {"type": "name_regex", "pattern": ".*", "min": 1}}
    },
    "policy_groups": {
      "DNSProxy": {"mode": "manual", "exits": ["Auto"]}
    },
    "packs": []
  }
}`)
	writeMainTestFile(t, filepath.Join(dir, "localclash-intent.json"), `{"version":4,"policy_template":"old","proxy_groups":{},"packs":[]}`)
	writeMainTestPackIndex(t, state.Paths.RulesCacheDir)
	writeMainTestFile(t, state.Paths.CorePath, "#!/bin/sh\nif [ \"$1\" = -v ]; then echo 'Mihomo template test'; fi\nexit 0\n")
	if err := os.Chmod(state.Paths.CorePath, 0o755); err != nil {
		t.Fatal(err)
	}

	result, warnings, err := applyTemplateInput(context.Background(), configInput{
		Version:                1,
		Template:               policytemplate.TemplateLocalClashDefault,
		RuntimeProfile:         runtimeprofile.ModeRouter,
		Core:                   runtimeprofile.CoreMeta,
		AllowOverwriteModified: true,
		ResetPatches:           true,
		RefreshSubscription:    true,
	}, state)
	if err != nil {
		t.Fatal(err)
	}
	if len(warnings) != 0 {
		t.Fatalf("warnings = %v", warnings)
	}
	transaction, ok := result["transaction"].(map[string]any)
	if !ok || transaction["committed"] != true {
		t.Fatalf("transaction = %#v", result["transaction"])
	}
	config, err := localconfig.Load(filepath.Join(dir, "localclash-intent.json"))
	if err != nil {
		t.Fatal(err)
	}
	auto := config.ProxyGroups["Auto"]
	if config.PolicyTemplate != policytemplate.TemplateLocalClashDefault || auto.Capability != "" || auto.Match == nil || auto.Match.Pattern != ".*" {
		t.Fatalf("committed intent = %+v", config)
	}
	if _, err := os.Stat(filepath.Join(runtimeRoot, "capabilities", "auto-available.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("removed g204 snapshot should not be created: %v", err)
	}
	if _, err := os.Stat(state.Paths.GeneratedConfig); err != nil {
		t.Fatalf("generated config missing: %v", err)
	}
	if _, err := os.Stat(mihomotest.DefaultAttestationPath(state.Paths.MihomoRuntimeDir)); err != nil {
		t.Fatalf("attestation missing: %v", err)
	}

	// A later policy update must commit using the last good source artifact if
	// the origin returns HTTP 522, while carrying its warning to the caller.
	unavailable.Store(true)
	result, warnings, err = applyTemplateInput(context.Background(), configInput{
		Version:                1,
		Template:               policytemplate.TemplateLocalClashDefault,
		RuntimeProfile:         runtimeprofile.ModeRouter,
		Core:                   runtimeprofile.CoreMeta,
		AllowOverwriteModified: true,
		ResetPatches:           true,
		RefreshSubscription:    true,
	}, state)
	if err != nil {
		t.Fatal(err)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "HTTP 522") || !strings.Contains(warnings[0], "using cached") {
		t.Fatalf("cache warning not propagated: %v", warnings)
	}
	transaction, ok = result["transaction"].(map[string]any)
	if !ok || transaction["committed"] != true {
		t.Fatalf("cached subscription transaction did not commit: %#v", result)
	}
}

func TestRunProductConfigStatusRejectsInvalidUserProfile(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("LOCALCLASH_WORKDIR", dir)
	t.Chdir(dir)
	writeMainTestFile(t, "localclash-runtime.json", `{"version":2,"mode":"router","core":"meta"}`)
	writeMainTestFile(t, "localclash-user.json", `{"rules":["MATCH,DIRECT"]}`)

	err := run([]string{"config", "status", "--json"})
	if err == nil || !strings.Contains(err.Error(), "rules") || !strings.Contains(err.Error(), "localclash-user.json") {
		t.Fatalf("config status error = %v, want banned user profile key", err)
	}
}

func TestCoreDownloadDefaultsToSelectedSmartFlavor(t *testing.T) {
	dir := t.TempDir()
	profile := filepath.Join(dir, runtimeprofile.DefaultPath)
	writeMainTestFile(t, profile, `{"version":2,"mode":"router","core":"smart"}`)
	catalog, err := os.ReadFile("internal/coredownload/testdata/smart-catalog.json")
	if err != nil {
		t.Fatal(err)
	}
	requests := 0
	var metadata *httptest.Server
	metadata = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if r.URL.Path == "/catalog.json" {
			w.Write(catalog)
			return
		}
		if r.URL.Path == "/repos/qoli/mihomo-smart-maintenance/releases" {
			json.NewEncoder(w).Encode([]any{
				map[string]any{"tag_name": "older", "published_at": "2026-12-03T12:00:00Z"},
				map[string]any{"tag_name": "smart-test", "prerelease": true, "published_at": "2026-12-04T23:51:35Z"},
			})
			return
		}
		if r.URL.Path != "/repos/qoli/mihomo-smart-maintenance/releases/tags/smart-test" {
			t.Errorf("unexpected release request %s", r.URL.Path)
		}
		json.NewEncoder(w).Encode(map[string]any{
			"tag_name": "smart-test", "prerelease": true,
			"assets": []any{
				map[string]any{"name": "catalog.json", "browser_download_url": metadata.URL + "/catalog.json", "size": len(catalog), "digest": fmt.Sprintf("sha256:%x", sha256.Sum256(catalog))},
				map[string]any{"name": "mihomo-linux-arm64-smart-ud7c67333617e-p179750a4e000.gz", "browser_download_url": "https://example.com/smart.gz", "size": 100, "digest": "sha256:" + strings.Repeat("a", 64)},
			},
		})
	}))
	defer metadata.Close()
	t.Setenv("LOCALCLASH_GITHUB_MIRROR", "")
	t.Setenv("LOCALCLASH_GITHUB_API_MIRRORS", metadata.URL)
	output := captureStdout(t, func() error {
		return runCoreDownload([]string{"--target", "router", "--arch", "arm64", "--dry-run"}, appinit.RuntimeState{Paths: appinit.RuntimePaths{RuntimeProfilePath: profile}})
	})
	if requests != 3 || !strings.Contains(output, "flavor: smart\n") || strings.Contains(output, "flavor: meta") || !strings.Contains(output, "repository: qoli/mihomo-smart-maintenance\n") || !strings.Contains(output, "release: smart-test\n") {
		t.Fatalf("core download requests=%d output=%s", requests, output)
	}
}

func TestRunProductComponentUpdateMihomoRefreshesCoreVersionCache(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("LOCALCLASH_WORKDIR", dir)
	t.Chdir(dir)
	core := filepath.Join(dir, runtimeprofile.MetaCorePath)
	oldDownloadCore := downloadCore
	downloadCore = func(ctx context.Context, opts coredownload.Options) ([]coredownload.Result, error) {
		if opts.Flavor != coredownload.FlavorMeta {
			t.Fatalf("requested flavor = %q, want selected meta only", opts.Flavor)
		}
		meta := filepath.Join(opts.OutputDir, "linux-"+runtime.GOARCH, runtimeprofile.ManagedMetaCoreName)
		writeMainExecutableCore(t, meta, "Mihomo component update")
		return []coredownload.Result{
			{OutputPath: meta, Flavor: coredownload.FlavorMeta, Target: opts.Target},
		}, nil
	}
	t.Cleanup(func() {
		downloadCore = oldDownloadCore
	})

	output := captureStdout(t, func() error {
		return run([]string{"component", "update", "mihomo", "--json"})
	})
	var result struct {
		OK       bool     `json:"ok"`
		Changed  bool     `json:"changed"`
		Warnings []string `json:"warnings"`
	}
	if err := json.Unmarshal([]byte(output), &result); err != nil {
		t.Fatalf("component update JSON = %q, error = %v", output, err)
	}
	if !result.OK || !result.Changed || len(result.Warnings) != 0 {
		t.Fatalf("component update result = %+v, want ok without cache warning", result)
	}
	cache := readMainCoreCache(t, appinit.CoreVersionCachePath(filepath.Join(dir, ".runtime")))
	if cache.CorePath != core || cache.Version != "Mihomo component update" {
		t.Fatalf("cache = %+v, want refreshed component update core %s", cache, core)
	}
}

func TestRunProductComponentUpdateMihomoReportsIdenticalSelectedCoreUnchanged(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("LOCALCLASH_WORKDIR", dir)
	t.Chdir(dir)
	metaTarget := filepath.Join(dir, runtimeprofile.MetaCorePath)
	writeMainExecutableCore(t, metaTarget, "Mihomo identical meta")
	oldDownloadCore := downloadCore
	downloadCore = func(ctx context.Context, opts coredownload.Options) ([]coredownload.Result, error) {
		if opts.Flavor != coredownload.FlavorMeta {
			t.Fatalf("requested flavor = %q, want selected meta only", opts.Flavor)
		}
		meta := filepath.Join(opts.OutputDir, "linux-"+runtime.GOARCH, runtimeprofile.ManagedMetaCoreName)
		writeMainExecutableCore(t, meta, "Mihomo identical meta")
		return []coredownload.Result{
			{OutputPath: meta, Flavor: coredownload.FlavorMeta, Target: opts.Target},
		}, nil
	}
	t.Cleanup(func() { downloadCore = oldDownloadCore })

	output := captureStdout(t, func() error {
		return run([]string{"component", "update", "mihomo", "--json"})
	})
	var result struct {
		OK      bool `json:"ok"`
		Changed bool `json:"changed"`
		Status  struct {
			Changed  bool     `json:"changed"`
			Promoted []string `json:"promoted"`
		} `json:"status"`
	}
	if err := json.Unmarshal([]byte(output), &result); err != nil {
		t.Fatalf("component update JSON = %q, error = %v", output, err)
	}
	if !result.OK || result.Changed || result.Status.Changed || len(result.Status.Promoted) != 0 {
		t.Fatalf("component update result = %+v, want byte-identical selected core unchanged without promotion", result)
	}
}

func TestRunProductComponentUpdateDashboardReportsOptionalSkip(t *testing.T) {
	dir := t.TempDir()
	state := appinit.RuntimeState{Paths: appinit.RuntimePaths{MihomoRuntimeDir: filepath.Join(dir, ".runtime", "mihomo")}}
	oldDownloadDashboard := downloadDashboard
	downloadDashboard = func(context.Context, dashboard.Options) (dashboard.Result, error) {
		return dashboard.Result{}, dashboard.UnavailableError{Attempts: 5, Err: errors.New("all endpoints failed")}
	}
	t.Cleanup(func() { downloadDashboard = oldDownloadDashboard })

	output := captureStdout(t, func() error {
		return runProductComponentUpdate([]string{"dashboard", "--json"}, state)
	})
	var result struct {
		OK      bool `json:"ok"`
		Changed bool `json:"changed"`
		Status  struct {
			Skipped                 bool `json:"skipped"`
			Attempts                int  `json:"attempts"`
			ExistingAssetsPreserved bool `json:"existing_assets_preserved"`
		} `json:"status"`
		Warnings []string `json:"warnings"`
	}
	if err := json.Unmarshal([]byte(output), &result); err != nil {
		t.Fatalf("component update JSON = %q, error = %v", output, err)
	}
	if !result.OK || result.Changed || !result.Status.Skipped || result.Status.Attempts != 5 || !result.Status.ExistingAssetsPreserved {
		t.Fatalf("component update result = %+v, want visible optional skip", result)
	}
	if len(result.Warnings) != 1 || !strings.Contains(result.Warnings[0], "Dashboard is optional") {
		t.Fatalf("warnings = %v, want optional Dashboard warning", result.Warnings)
	}
}

func TestExecuteDesiredStateContinuesWhenOptionalDashboardIsUnavailable(t *testing.T) {
	dir := t.TempDir()
	state := appinit.RuntimeState{Paths: appinit.RuntimePaths{MihomoRuntimeDir: filepath.Join(dir, ".runtime", "mihomo")}}
	oldDownloadDashboard := downloadDashboard
	downloadDashboard = func(context.Context, dashboard.Options) (dashboard.Result, error) {
		return dashboard.Result{}, dashboard.UnavailableError{Attempts: 5, Err: errors.New("all endpoints failed")}
	}
	t.Cleanup(func() { downloadDashboard = oldDownloadDashboard })

	changes, warnings, err := executeDesiredState(desiredStateInput{
		Version: 1,
		Mode:    "execute",
		Components: &desiredComponents{
			Dashboard: "installed_or_latest",
		},
	}, state)
	if err != nil {
		t.Fatal(err)
	}
	if len(changes) != 0 {
		t.Fatalf("changes = %v, want no false dashboard update", changes)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "Dashboard is optional") {
		t.Fatalf("warnings = %v, want optional Dashboard warning", warnings)
	}
}

func TestExecuteDesiredConfigRefreshesCoreVersionCacheAfterRuntimeProfileSwitch(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("LOCALCLASH_WORKDIR", dir)
	t.Chdir(dir)
	meta := filepath.Join(dir, runtimeprofile.MetaCorePath)
	smart := filepath.Join(dir, runtimeprofile.SmartCorePath)
	writeMainExecutableCore(t, meta, "Mihomo meta")
	writeMainExecutableCore(t, smart, "Mihomo smart")
	state := appinit.Bootstrap(context.Background(), appinit.Options{})

	changed, warnings, err := executeDesiredConfig(context.Background(), &desiredConfig{
		RuntimeProfile: runtimeprofile.ModeRouter,
		Core:           runtimeprofile.CoreSmart,
	}, state)
	if err != nil {
		t.Fatal(err)
	}
	if !changed || len(warnings) != 0 {
		t.Fatalf("changed=%v warnings=%v, want profile switch without warnings", changed, warnings)
	}
	cache := readMainCoreCache(t, appinit.CoreVersionCachePath(filepath.Join(dir, ".runtime")))
	if cache.CorePath != smart || cache.Version != "Mihomo smart" || !cache.SmartSupported {
		t.Fatalf("cache = %+v, want smart core refresh", cache)
	}
}

func TestRunProductRuntimeStartRefreshesCoreVersionCache(t *testing.T) {
	dir := t.TempDir()
	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/version" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"meta":true}`)
	}))
	defer controller.Close()
	t.Setenv("LOCALCLASH_WORKDIR", dir)
	t.Chdir(dir)
	core := filepath.Join(dir, runtimeprofile.MetaCorePath)
	writeMainExecutableCore(t, core, "Mihomo runtime start")
	writeMainCoreCache(t, appinit.CoreVersionCachePath(filepath.Join(dir, ".runtime")), core, "Mihomo stale")
	config := filepath.Join(dir, ".runtime", "mihomo", "config.yaml")
	writeMainTestFile(t, config, "mixed-port: 7890\nexternal-controller: "+strings.TrimPrefix(controller.URL, "http://")+"\n")

	output := captureStdout(t, func() error {
		return run([]string{"runtime", "start", "--json"})
	})
	var result struct {
		OK     bool `json:"ok"`
		Status struct {
			PID int `json:"pid"`
		} `json:"status"`
		Warnings []string `json:"warnings"`
	}
	if err := json.Unmarshal([]byte(output), &result); err != nil {
		t.Fatalf("runtime start JSON = %q, error = %v", output, err)
	}
	if result.Status.PID > 0 {
		t.Cleanup(func() {
			if process, err := os.FindProcess(result.Status.PID); err == nil {
				defer process.Release()
				_ = process.Kill()
				_, _ = process.Wait()
			}
		})
	}
	if !result.OK || result.Status.PID == 0 {
		t.Fatalf("runtime start result = %+v, want started runtime", result)
	}
	cache := readMainCoreCache(t, appinit.CoreVersionCachePath(filepath.Join(dir, ".runtime")))
	if cache.CorePath != core || cache.Version != "Mihomo runtime start" {
		t.Fatalf("cache = %+v, want runtime start refresh", cache)
	}
}

func TestRunProductRuntimeRestartAcceptsStrategy(t *testing.T) {
	dir := t.TempDir()
	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/version" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"meta":true}`)
	}))
	defer controller.Close()
	t.Setenv("LOCALCLASH_WORKDIR", dir)
	t.Chdir(dir)
	core := filepath.Join(dir, runtimeprofile.MetaCorePath)
	writeMainExecutableCore(t, core, "Mihomo runtime restart")
	config := filepath.Join(dir, ".runtime", "mihomo", "config.yaml")
	writeMainTestFile(t, config, "mixed-port: 7890\nexternal-controller: "+strings.TrimPrefix(controller.URL, "http://")+"\n")

	output := captureStdout(t, func() error {
		return run([]string{"runtime", "restart", "--strategy", "process_restart", "--json"})
	})
	var result struct {
		OK     bool `json:"ok"`
		Status struct {
			AppliedStrategy string `json:"applied_strategy"`
			Start           struct {
				PID int `json:"pid"`
			} `json:"start"`
		} `json:"status"`
	}
	if err := json.Unmarshal([]byte(output), &result); err != nil {
		t.Fatalf("runtime restart JSON = %q, error = %v", output, err)
	}
	if result.Status.Start.PID > 0 {
		t.Cleanup(func() {
			if process, err := os.FindProcess(result.Status.Start.PID); err == nil {
				defer process.Release()
				_ = process.Kill()
				_, _ = process.Wait()
			}
		})
	}
	if !result.OK || result.Status.AppliedStrategy != "process_restart" || result.Status.Start.PID == 0 {
		t.Fatalf("runtime restart result = %+v, want process_restart runtime", result)
	}
}

func TestRunDoctorUsesLiveCoreProbeWhenBootstrapUsesCachedVersion(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("LOCALCLASH_WORKDIR", dir)
	t.Chdir(dir)
	core := filepath.Join(dir, runtimeprofile.MetaCorePath)
	countPath := filepath.Join(dir, "version-count")
	writeMainCountingCore(t, core, countPath, "Mihomo doctor live")
	writeMainCoreCache(t, appinit.CoreVersionCachePath(filepath.Join(dir, ".runtime")), core, "Mihomo cached")

	_ = captureStdout(t, func() error {
		return run([]string{"doctor", "--json"})
	})
	if got := readMainCount(t, countPath); got != 1 {
		t.Fatalf("doctor core -v count = %d, want 1 live probe", got)
	}
}

func startFakeRuntime(t *testing.T, core, workDir, config string) *exec.Cmd {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(core), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(core, []byte("#!/bin/sh\nif [ \"$1\" = \"-v\" ]; then echo \"mihomo fake\"; exit 0; fi\nsleep 300\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(core, "-d", workDir, "-f", config)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	})
	return cmd
}

type mainCoreCache struct {
	CorePath       string `json:"core_path"`
	Version        string `json:"version"`
	SmartSupported bool   `json:"smart_supported"`
	UpdatedAt      string `json:"updated_at"`
}

func writeMainExecutableCore(t *testing.T, path, version string) {
	t.Helper()
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = \"-v\" ]; then echo " + strconv.Quote(version) + "; exit 0; fi\n" +
		"for arg in \"$@\"; do if [ \"$arg\" = \"-t\" ]; then echo ok; exit 0; fi; done\n" +
		"sleep 300\n"
	writeMainTestFile(t, path, script)
	if err := os.Chmod(path, 0o755); err != nil {
		t.Fatal(err)
	}
}

func writeMainCountingCore(t *testing.T, path, countPath, version string) {
	t.Helper()
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = \"-v\" ]; then\n" +
		"  count=0\n" +
		"  [ -f " + strconv.Quote(countPath) + " ] && count=$(cat " + strconv.Quote(countPath) + ")\n" +
		"  count=$((count + 1))\n" +
		"  echo \"$count\" > " + strconv.Quote(countPath) + "\n" +
		"  echo " + strconv.Quote(version) + "\n" +
		"  exit 0\n" +
		"fi\n" +
		"for arg in \"$@\"; do if [ \"$arg\" = \"-t\" ]; then echo ok; exit 0; fi; done\n" +
		"sleep 300\n"
	writeMainTestFile(t, path, script)
	if err := os.Chmod(path, 0o755); err != nil {
		t.Fatal(err)
	}
}

func writeMainCoreCache(t *testing.T, path, corePath, version string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	cache := mainCoreCache{
		CorePath:       corePath,
		Version:        version,
		SmartSupported: strings.Contains(strings.ToLower(version), "smart"),
		UpdatedAt:      "2026-05-28T09:00:00Z",
	}
	data, err := json.MarshalIndent(cache, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(data, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readMainCoreCache(t *testing.T, path string) mainCoreCache {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var cache mainCoreCache
	if err := json.Unmarshal(data, &cache); err != nil {
		t.Fatal(err)
	}
	return cache
}

func readMainCount(t *testing.T, path string) int {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	count, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatal(err)
	}
	return count
}

func captureStdout(t *testing.T, fn func() error) string {
	t.Helper()
	output, err := captureStdoutAllowError(t, fn)
	if err != nil {
		t.Fatal(err)
	}
	return output
}

func captureStdoutAllowError(t *testing.T, fn func() error) (string, error) {
	t.Helper()
	original := os.Stdout
	reader, writer, err := os.Pipe()
	if err != nil {
		return "", err
	}
	defer func() {
		os.Stdout = original
		_ = writer.Close()
		_ = reader.Close()
	}()
	type capturedOutput struct {
		data []byte
		err  error
	}
	read := make(chan capturedOutput, 1)
	go func() {
		data, readErr := io.ReadAll(reader)
		read <- capturedOutput{data: data, err: readErr}
	}()
	os.Stdout = writer
	err = fn()
	if closeErr := writer.Close(); closeErr != nil && err == nil {
		err = closeErr
	}
	os.Stdout = original
	output := <-read
	if output.err != nil {
		return "", output.err
	}
	return string(output.data), err
}

func writeMainTestFile(t *testing.T, path string, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	var data []byte
	var err error
	switch filepath.Ext(path) {
	case ".json":
		var doc any
		if err := yaml.Unmarshal([]byte(content), &doc); err != nil {
			t.Fatal(err)
		}
		data, err = json.MarshalIndent(doc, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
	case ".gob":
		gob.Register(map[string]any{})
		gob.Register([]any{})
		var doc map[string]any
		if err := yaml.Unmarshal([]byte(content), &doc); err != nil {
			t.Fatal(err)
		}
		file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
		if err != nil {
			t.Fatal(err)
		}
		encodeErr := gob.NewEncoder(file).Encode(struct {
			Version int
			Data    map[string]any
			Raw     []byte
		}{Version: 1, Data: doc, Raw: []byte(content)})
		closeErr := file.Close()
		if encodeErr != nil {
			t.Fatal(encodeErr)
		}
		if closeErr != nil {
			t.Fatal(closeErr)
		}
		return
	default:
		data = []byte(content)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func writeMainTestPackIndex(t *testing.T, cacheDir string) {
	t.Helper()
	if err := rules.WritePackIndex(rules.PackIndexPath(cacheDir), map[string]rules.PackCache{
		"blackmatrix7": {
			Version:    1,
			Source:     "blackmatrix7",
			Adapter:    "blackmatrix7",
			Renderable: true,
			Packs: []rules.Pack{{
				ID:         "OpenAI",
				Name:       "OpenAI",
				Target:     "AI",
				Renderable: true,
				Components: []rules.Component{{
					ID:         "OpenAI",
					Behavior:   "classical",
					Format:     "yaml",
					OrderClass: "mixed",
					URL:        "https://example.com/OpenAI.yaml",
					Path:       "./rule-packs/blackmatrix7/OpenAI.yaml",
				}},
			}},
		},
	}); err != nil {
		t.Fatal(err)
	}
}

func TestUpdateConfigTestRevalidatesChangedProvider(t *testing.T) {
	dir := t.TempDir()
	work := filepath.Join(dir, "runtime")
	config := filepath.Join(work, "config.yaml")
	provider := filepath.Join(work, "providers", "pool.yaml")
	core := filepath.Join(dir, "lc-mihomo-meta")
	t.Setenv("VALIDATION_COUNT", filepath.Join(dir, "executions"))
	script := "#!/bin/sh\nif [ \"$1\" = '-v' ]; then echo 'Mihomo Meta test'; else echo test >> \"$VALIDATION_COUNT\"; fi\n"
	if err := os.WriteFile(core, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	writeMainTestFile(t, config, "mode: rule\n")
	writeMainTestFile(t, provider, "proxies: []\n")
	proof, err := mihomotest.Test(t.Context(), mihomotest.TestOptions{
		ValidationOptions: mihomotest.ValidationOptions{CorePath: core, ConfigPath: config, WorkDir: work, BindRuntimeMaterials: true},
		Record:            true, PromotedConfigPath: config,
	})
	if err != nil {
		t.Fatal(err)
	}
	resultPath := filepath.Join(dir, "policy-template-sync.json")
	data, err := json.Marshal(map[string]any{"ok": true, "status": map[string]any{
		"transaction": map[string]bool{"committed": true}, "validation": proof,
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(resultPath, data, 0o600); err != nil {
		t.Fatal(err)
	}
	check := func(wantCached bool) {
		t.Helper()
		raw := captureStdout(t, func() error {
			return runMihomoConfigTest([]string{"--core", core, "--config", config, "--workdir", work, "--reuse-from", resultPath, "--json"}, appinit.RuntimeState{})
		})
		var result mihomotest.TestResult
		if err := json.Unmarshal([]byte(raw), &result); err != nil || !result.Passed || result.Cached != wantCached {
			t.Fatalf("cached=%t passed=%t err=%v", result.Cached, result.Passed, err)
		}
	}
	check(true)
	writeMainTestFile(t, provider, "proxies: [{name: changed}]\n")
	check(false)
	count, err := os.ReadFile(os.Getenv("VALIDATION_COUNT"))
	if err != nil || string(count) != "test\ntest\n" {
		t.Fatalf("expected one initial and one repeat validation, got %q, %v", count, err)
	}
}
