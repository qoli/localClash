package configpatch

import (
	"context"
	"encoding/gob"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"localclash/internal/configplan"
	"localclash/internal/localconfig"
	"localclash/internal/policytemplate"
	"localclash/internal/rules"
)

func TestImportPolicyTemplateWritesCanonicalPatchesAndCompiledIntent(t *testing.T) {
	dir := t.TempDir()
	templatesDir := filepath.Join(dir, "policy-templates")
	writeTestFile(t, filepath.Join(templatesDir, "minimal.json"), `{
  "id": "minimal",
  "name": "Minimal",
  "description": "Minimal template.",
  "config": {
    "version": 4,
    "policy_template": "minimal",
    "proxy_groups": {
      "DIRECT-ONLY": {"mode": "direct"}
    }
  }
}`)
	result, err := ImportPolicyTemplate(context.Background(), ImportTemplateOptions{
		RegistryDir:        filepath.Join(dir, "patches"),
		PolicyTemplatesDir: templatesDir,
		PolicyTemplate:     "minimal",
		ConfigPath:         filepath.Join(dir, "localclash-intent.json"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if !result.Imported || len(result.Patches) != 1 {
		t.Fatalf("import result = %+v, want one imported patch", result)
	}
	if _, err := os.Stat(filepath.Join(dir, "patches", "default.minimal.v1_minimal-template.json")); err != nil {
		t.Fatalf("canonical patch file missing: %v", err)
	}
	config, err := localconfig.Load(filepath.Join(dir, "localclash-intent.json"))
	if err != nil {
		t.Fatal(err)
	}
	if config.Generated == nil || config.Generated.Source != "patch_registry" || config.Generated.RegistryHash == "" {
		t.Fatalf("compiled metadata = %+v, want patch_registry hash", config.Generated)
	}
	second, err := ImportPolicyTemplate(t.Context(), ImportTemplateOptions{RegistryDir: filepath.Join(dir, "patches"), PolicyTemplatesDir: templatesDir, PolicyTemplate: "minimal", ConfigPath: filepath.Join(dir, "localclash-intent.json"), ResetPatches: true})
	if err != nil || second.Imported || second.RegistryHash != result.RegistryHash {
		t.Fatalf("unchanged template was rewritten: %+v %v", second, err)
	}
	if _, ok := config.ProxyGroups["DIRECT-ONLY"]; !ok {
		t.Fatalf("compiled proxy groups = %+v, want DIRECT-ONLY", config.ProxyGroups)
	}
}

func TestOfficialGroupBindingsMatchRegistryCompilation(t *testing.T) {
	dir := t.TempDir()
	opts := ImportTemplateOptions{RegistryDir: filepath.Join(dir, RegistryDirName), ConfigPath: filepath.Join(dir, "localclash-intent.json"), PolicyTemplatesDir: filepath.Join("..", "..", policytemplate.DefaultDir), PolicyTemplate: policytemplate.TemplateLocalClashDefault, SkipArtifactBuild: true}
	for _, choices := range []policytemplate.Choices{{}, {"cloudflare": true, "binance": true, "netflix": true, "quic": true, "media": false}, {"ai": false, "apple": false, "communication": false, "download": false, "games": false, "media": false}} {
		if err := policytemplate.SaveChoices(dir, choices); err != nil {
			t.Fatal(err)
		}
		want, _, err := policytemplate.BuildWithChoices(opts.PolicyTemplatesDir, opts.PolicyTemplate, choices)
		if err != nil {
			t.Fatal(err)
		}
		result, err := ImportPolicyTemplate(t.Context(), opts)
		if err != nil {
			t.Fatal(err)
		}
		got, hash, err := Compile(opts.RegistryDir, opts.PolicyTemplate, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if hash != result.RegistryHash || len(result.Patches) != 1 || result.Patches[0].PatchID != defaultPatchID {
			t.Fatalf("bad registry: %v", result.Patches)
		}
		got.Generated = nil
		if canonicalHash(got) != canonicalHash(want) {
			t.Fatalf("registry differs from preview for %v", choices)
		}
		registry, err := Load(opts.RegistryDir)
		if err != nil {
			t.Fatal(err)
		}
		alternate, _, err := policytemplate.PatchSourcesWithChoices(opts.PolicyTemplatesDir, opts.PolicyTemplate, choices)
		if err != nil {
			t.Fatal(err)
		}
		alternate[0].Path = filepath.Join("/physical/workspace", "policy-templates", "localclash-default.json")
		if !registry.MatchesTemplate(alternate) {
			t.Fatal("same template accessed via another workspace path was reported out of sync")
		}
		alternate[0].Config.Packs[0].Target = "Changed"
		if registry.MatchesTemplate(alternate) {
			t.Fatal("a changed target was reported as installed")
		}
		for _, op := range []string{"upsert_patch", "remove_patch", "set_patch_status", "reorder_patch"} {
			if _, _, _, _, err := previewOperations(registry, []Operation{{Op: op, PatchID: defaultPatchID, Status: StatusDisabled}}); err == nil || !strings.Contains(err.Error(), "read-only") {
				t.Fatalf("unexpected %s: %v", op, err)
			}
		}
		for _, forged := range []Operation{
			{Op: "upsert_patch", PatchID: "user.office", Source: SourcePolicyTemplate},
			{Op: "upsert_patch", PatchID: minimalPatchID, Source: SourceUser},
		} {
			if _, _, _, _, err := previewOperations(registry, []Operation{forged}); err == nil || !strings.Contains(err.Error(), "reserved") {
				t.Fatalf("forged template ownership: %v", err)
			}
		}
	}
}

func TestTemplateRefreshPreservesSelectorsReferencedByUserPatches(t *testing.T) {
	dir := t.TempDir()
	opts := ImportTemplateOptions{
		RegistryDir: filepath.Join(dir, RegistryDirName), ConfigPath: filepath.Join(dir, "localclash-intent.json"),
		PolicyTemplatesDir: filepath.Join("..", "..", policytemplate.DefaultDir),
		PolicyTemplate:     policytemplate.TemplateLocalClashDefault, SkipArtifactBuild: true,
	}
	user := Patch{
		Version: PatchVersion, PatchID: "user.office", Title: "Office", Source: SourceUser,
		OrderID: "1000.000000", Status: StatusEnabled,
		Overlay: configplan.OverlayIntent{PolicyGroups: []configplan.OverlayPolicyGroupIntent{
			{ID: "Office", Mode: "manual", Exits: []string{"🎞 媒体", "DIRECT"}},
		}},
	}
	if err := writePatch(opts.RegistryDir, user); err != nil {
		t.Fatal(err)
	}
	installed, err := ImportPolicyTemplate(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if err := policytemplate.SaveChoices(dir, policytemplate.Choices{"media": false}); err != nil {
		t.Fatal(err)
	}
	_, _, err = RefreshSelectedPolicyTemplate(t.Context(), opts.RegistryDir, opts.PolicyTemplatesDir, opts.ConfigPath)
	if err == nil || !strings.Contains(err.Error(), "user.office") || !strings.Contains(err.Error(), "🎞 媒体") {
		t.Fatalf("missing dependency error: %v", err)
	}
	registry, err := Load(opts.RegistryDir)
	if err != nil || registry.Hash(opts.PolicyTemplate) != installed.RegistryHash {
		t.Fatalf("rejected sync changed the registry: %v", err)
	}
	current, err := localconfig.Load(opts.ConfigPath)
	if err != nil || current.PolicyGroups["🎞 媒体"].Mode == "" || current.PolicyGroups["Office"].Mode == "" {
		t.Fatalf("rejected sync changed the active selectors: %v", err)
	}
}

func TestImportPolicyTemplateRefreshesOnlyPolicyTemplatePatches(t *testing.T) {
	dir := t.TempDir()
	templatesDir := filepath.Join(dir, "policy-templates")
	writeTestFile(t, filepath.Join(templatesDir, "localclash-default.json"), `{
  "id": "localclash-default",
  "name": "Default",
  "description": "Default template.",
  "config": {
    "version": 4,
    "policy_template": "localclash-default",
    "proxy_groups": {
      "NewDirect": {"mode": "direct"}
    }
  }
}`)
	registryDir := filepath.Join(dir, "patches")
	writePatchJSON(t, filepath.Join(registryDir, "default.old_old-default.json"), Patch{
		Version: PatchVersion,
		PatchID: "default.old",
		Title:   "Old Default",
		Source:  SourcePolicyTemplate,
		Status:  StatusEnabled,
		OrderID: "0200.000000",
		Overlay: configplan.OverlayIntent{
			ProxyGroups: []configplan.OverlayProxyGroupIntent{{ID: "OldDirect", Mode: "direct"}},
		},
	})
	writePatchJSON(t, filepath.Join(registryDir, "user.keep_keep.json"), Patch{
		Version: PatchVersion,
		PatchID: "user.keep",
		Title:   "Keep",
		Source:  SourceUser,
		Status:  StatusEnabled,
		OrderID: "1000.000000",
		Overlay: configplan.OverlayIntent{
			PolicyGroups: []configplan.OverlayPolicyGroupIntent{{ID: "UserPolicy", Mode: "manual", Exits: []string{"NewDirect"}}},
		},
	})

	result, err := ImportPolicyTemplate(context.Background(), ImportTemplateOptions{
		RegistryDir:         registryDir,
		PolicyTemplatesDir:  templatesDir,
		PolicyTemplate:      "localclash-default",
		RefreshTemplateOnly: true,
		ConfigPath:          filepath.Join(dir, "localclash-intent.json"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if !result.RefreshTemplateOnly || result.ResetPatches {
		t.Fatalf("result refresh=%v reset=%v, want template-only refresh", result.RefreshTemplateOnly, result.ResetPatches)
	}
	if _, err := os.Stat(filepath.Join(registryDir, "default.old_old-default.json")); !os.IsNotExist(err) {
		t.Fatalf("old policy template patch should be removed, err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(registryDir, "user.keep_keep.json")); err != nil {
		t.Fatalf("user patch should be preserved: %v", err)
	}
	registry, err := Load(registryDir)
	if err != nil {
		t.Fatal(err)
	}
	if record, ok := registry.ByID["default.localclash-default.v1"]; !ok || record.Patch.Source != SourcePolicyTemplate {
		t.Fatalf("new policy template patch = %+v, want source policy_template", record)
	}
	config, err := localconfig.Load(filepath.Join(dir, "localclash-intent.json"))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := config.ProxyGroups["OldDirect"]; ok {
		t.Fatalf("compiled config retained old policy template group: %+v", config.ProxyGroups)
	}
	if _, ok := config.ProxyGroups["NewDirect"]; !ok {
		t.Fatalf("compiled config missing new policy template group: %+v", config.ProxyGroups)
	}
	if _, ok := config.PolicyGroups["UserPolicy"]; !ok {
		t.Fatalf("compiled config missing preserved user policy group: %+v", config.PolicyGroups)
	}
}

func TestRefreshSelectedPolicyTemplateReplacesCompiledTemplateGroupsWithoutNameMigration(t *testing.T) {
	dir := t.TempDir()
	templatesDir := filepath.Join(dir, "policy-templates")
	writeTestFile(t, filepath.Join(templatesDir, "localclash-default.json"), `{
  "id": "localclash-default",
  "name": "Default",
  "description": "Default template.",
  "config": {
    "version": 4,
    "policy_template": "localclash-default",
    "proxy_groups": {
      "ChatGPT-current": {"mode": "auto", "capability": "openai.chatgpt.oauth_statsig.v1", "optional": true}
    }
  }
}`)
	registryDir := filepath.Join(dir, "patches")
	writePatchJSON(t, filepath.Join(registryDir, "default.old_old-default.json"), Patch{
		Version: PatchVersion, PatchID: "default.old", Title: "Old Default",
		Source: SourcePolicyTemplate, Status: StatusEnabled, OrderID: "0200.000000",
		Overlay: configplan.OverlayIntent{ProxyGroups: []configplan.OverlayProxyGroupIntent{{
			ID: "ChatGPT-old", Mode: "auto", Capability: "openai.chatgpt.statsig.v1", Optional: true,
		}}},
	})
	writePatchJSON(t, filepath.Join(registryDir, "user.keep_keep.json"), Patch{
		Version: PatchVersion, PatchID: "user.keep", Title: "Keep",
		Source: SourceUser, Status: StatusEnabled, OrderID: "1000.000000",
		Overlay: configplan.OverlayIntent{ProxyGroups: []configplan.OverlayProxyGroupIntent{{ID: "UserGroup", Mode: "direct"}}},
	})
	configPath := filepath.Join(dir, "localclash-intent.json")
	writeTestFile(t, configPath, `{
  "version": 4,
  "policy_template": "localclash-default",
  "proxy_groups": {
    "ChatGPT-old": {"mode": "auto", "capability": "openai.chatgpt.statsig.v1", "optional": true}
  }
}`)

	_, refreshed, err := RefreshSelectedPolicyTemplate(context.Background(), registryDir, templatesDir, configPath)
	if err != nil {
		t.Fatal(err)
	}
	if !refreshed {
		t.Fatal("selected policy template was not refreshed")
	}
	config, err := localconfig.Load(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, exists := config.ProxyGroups["ChatGPT-old"]; exists {
		t.Fatalf("compiled intent retained old template-owned proxy group: %+v", config.ProxyGroups)
	}
	if current := config.ProxyGroups["ChatGPT-current"]; current.Capability != "openai.chatgpt.oauth_statsig.v1" {
		t.Fatalf("current template proxy group = %+v", current)
	}
	if _, exists := config.ProxyGroups["UserGroup"]; !exists {
		t.Fatalf("compiled intent lost user-owned proxy group: %+v", config.ProxyGroups)
	}
}

func TestImportPolicyTemplateResetPatchesReplacesConflictingUserPack(t *testing.T) {
	dir := t.TempDir()
	templatesDir := filepath.Join(dir, "policy-templates")
	writeTestFile(t, filepath.Join(templatesDir, "localclash-default.json"), `{
  "id": "localclash-default",
  "name": "Default",
  "description": "Default template.",
  "config": {
    "version": 4,
    "policy_template": "localclash-default",
    "packs": [{
      "source": "syncnext",
      "pack": "SyncnextUnbreak",
      "target": "DIRECT",
      "reason": "Latest default."
    }]
  }
}`)
	registryDir := filepath.Join(dir, "patches")
	writePatchJSON(t, filepath.Join(registryDir, "user.syncnext_user-syncnext.json"), Patch{
		Version: PatchVersion,
		PatchID: "user.syncnext",
		Title:   "Old Syncnext override",
		Source:  SourceUser,
		Status:  StatusEnabled,
		OrderID: "1000.000000",
		Overlay: configplan.OverlayIntent{Packs: []configplan.OverlayPackIntent{{
			Source: "syncnext",
			Pack:   "SyncnextUnbreak",
			Target: "⚡ 自动选择",
			Reason: "Local override.",
		}}},
	})

	result, err := ImportPolicyTemplate(context.Background(), ImportTemplateOptions{
		RegistryDir:        registryDir,
		PolicyTemplatesDir: templatesDir,
		PolicyTemplate:     "localclash-default",
		ResetPatches:       true,
		ConfigPath:         filepath.Join(dir, "localclash-intent.json"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if !result.ResetPatches || result.RefreshTemplateOnly {
		t.Fatalf("result reset=%v refresh=%v, want complete reset", result.ResetPatches, result.RefreshTemplateOnly)
	}
	if _, err := os.Stat(filepath.Join(registryDir, "user.syncnext_user-syncnext.json")); !os.IsNotExist(err) {
		t.Fatalf("conflicting user patch should be removed, err=%v", err)
	}
	registry, err := Load(registryDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(registry.Records) != 1 || registry.Records[0].Patch.Source != SourcePolicyTemplate {
		t.Fatalf("registry = %+v, want only imported policy-template patch", registry.Records)
	}
}

func TestImportPolicyTemplateRefreshRejectsPatchWithoutSource(t *testing.T) {
	dir := t.TempDir()
	templatesDir := filepath.Join(dir, "policy-templates")
	writeTestFile(t, filepath.Join(templatesDir, "minimal.json"), `{
  "id": "minimal",
  "name": "Minimal",
  "description": "Minimal template.",
  "config": {
    "version": 4,
    "policy_template": "minimal",
    "proxy_groups": {
      "DIRECT-ONLY": {"mode": "direct"}
    }
  }
}`)
	writeTestFile(t, filepath.Join(dir, "patches", "user.unknown_unknown.json"), `{
  "version": 1,
  "patch_id": "user.unknown",
  "title": "Unknown",
  "status": "enabled",
  "order_id": "1000.000000",
  "overlay": {}
}`)

	_, err := ImportPolicyTemplate(context.Background(), ImportTemplateOptions{
		RegistryDir:         filepath.Join(dir, "patches"),
		PolicyTemplatesDir:  templatesDir,
		PolicyTemplate:      "minimal",
		RefreshTemplateOnly: true,
		ConfigPath:          filepath.Join(dir, "localclash-intent.json"),
	})
	if err == nil || !strings.Contains(err.Error(), "patch source is required") {
		t.Fatalf("error = %v, want missing source failure", err)
	}
}

func TestLoadRejectsDuplicatePatchIDAndOrderID(t *testing.T) {
	dir := t.TempDir()
	patch := Patch{
		Version: PatchVersion,
		PatchID: "user.one",
		Title:   "One",
		Source:  SourceUser,
		Status:  StatusEnabled,
		OrderID: "1000.000000",
	}
	writePatchJSON(t, filepath.Join(dir, "user.one_one.json"), patch)
	patch.Title = "Duplicate"
	writePatchJSON(t, filepath.Join(dir, "user.one_duplicate.json"), patch)
	if _, err := Load(dir); err == nil || !strings.Contains(err.Error(), "duplicate patch_id") {
		t.Fatalf("Load duplicate id err = %v, want duplicate patch_id", err)
	}

	dir = t.TempDir()
	writePatchJSON(t, filepath.Join(dir, "user.one_one.json"), Patch{Version: PatchVersion, PatchID: "user.one", Title: "One", Source: SourceUser, Status: StatusEnabled, OrderID: "1000.000000"})
	writePatchJSON(t, filepath.Join(dir, "user.two_two.json"), Patch{Version: PatchVersion, PatchID: "user.two", Title: "Two", Source: SourceUser, Status: StatusDisabled, OrderID: "1000.000000"})
	if _, err := Load(dir); err == nil || !strings.Contains(err.Error(), "duplicate order_id") {
		t.Fatalf("Load duplicate order err = %v, want duplicate order_id", err)
	}
}

func TestPreviewOperationsManagePatchLifecycle(t *testing.T) {
	dir := t.TempDir()
	userPatch := Patch{Version: PatchVersion, PatchID: "user.one", Title: "One", Source: SourceUser, Status: StatusEnabled, OrderID: "1000.000000"}
	templatePatch := Patch{Version: PatchVersion, PatchID: "default.one", Title: "Default One", Source: SourcePolicyTemplate, Status: StatusEnabled, OrderID: "0200.000000"}
	writePatchJSON(t, filepath.Join(dir, "user.one_one.json"), userPatch)
	writePatchJSON(t, filepath.Join(dir, "default.one_default-one.json"), templatePatch)
	registry, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	records, _, _, impact, err := previewOperations(registry, []Operation{
		{Op: "remove_patch", PatchID: "user.one"},
		{Op: "remove_patch", PatchID: "default.one"},
	})
	if err != nil {
		t.Fatal(err)
	}
	recordsByID := byID(records)
	if _, ok := recordsByID["user.one"]; ok {
		t.Fatalf("user patch should be removed, records = %+v", records)
	}
	if got := recordsByID["default.one"].Patch.Status; got != StatusTombstoned {
		t.Fatalf("policy template patch status = %q, want tombstoned", got)
	}
	if len(impact.PatchesRemoved) != 1 || impact.PatchesRemoved[0] != "user.one" {
		t.Fatalf("impact removed = %+v, want user.one", impact.PatchesRemoved)
	}
}

func TestPreviewOperationsSetStatusAndReorder(t *testing.T) {
	dir := t.TempDir()
	writePatchJSON(t, filepath.Join(dir, "user.a_a.json"), Patch{Version: PatchVersion, PatchID: "user.a", Title: "A", Source: SourceUser, Status: StatusEnabled, OrderID: "1000.000000"})
	writePatchJSON(t, filepath.Join(dir, "user.b_b.json"), Patch{Version: PatchVersion, PatchID: "user.b", Title: "B", Source: SourceUser, Status: StatusEnabled, OrderID: "1001.000000"})
	writePatchJSON(t, filepath.Join(dir, "user.c_c.json"), Patch{Version: PatchVersion, PatchID: "user.c", Title: "C", Source: SourceUser, Status: StatusEnabled, OrderID: "1002.000000"})
	registry, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	records, operations, _, _, err := previewOperations(registry, []Operation{
		{Op: "set_patch_status", PatchID: "user.c", Status: StatusDisabled},
		{Op: "reorder_patch", PatchID: "user.c", AfterPatchID: "user.a", BeforePatchID: "user.b"},
	})
	if err != nil {
		t.Fatal(err)
	}
	record := byID(records)["user.c"]
	if record.Patch.Status != StatusDisabled {
		t.Fatalf("status = %q, want disabled", record.Patch.Status)
	}
	if record.Patch.OrderID != "1000.500000" || operations[1].NormalizedOrderID != "1000.500000" {
		t.Fatalf("order = %q normalized = %q, want midpoint", record.Patch.OrderID, operations[1].NormalizedOrderID)
	}
}

func TestPreviewOperationsRejectsAutoOrderAllocationWithInvalidActiveOrderID(t *testing.T) {
	registry := Registry{
		Dir: t.TempDir(),
		Records: []Record{{
			Patch: Patch{
				Version: PatchVersion,
				PatchID: "user.bad-order",
				Title:   "Bad Order",
				Source:  SourceUser,
				Status:  StatusEnabled,
				OrderID: "bad",
			},
		}},
	}

	_, _, _, _, err := previewOperations(registry, []Operation{{
		Op:      "upsert_patch",
		PatchID: "user.new",
		Overlay: configplan.OverlayIntent{
			ProxyGroups: []configplan.OverlayProxyGroupIntent{{ID: "Direct", Mode: "direct"}},
		},
	}})
	if err == nil || !strings.Contains(err.Error(), `patch "user.bad-order" has invalid order_id "bad"`) ||
		!strings.Contains(err.Error(), "rebuild the affected Patch with an explicit valid order_id") {
		t.Fatalf("error = %v, want explicit invalid active order_id error", err)
	}
}

func TestDraftAndApplyCurrentDraftWritesRegistryAndArtifacts(t *testing.T) {
	dir := t.TempDir()
	writeSubscriptionGob(t, filepath.Join(dir, "subscription.gob"))
	writeTestPackIndex(t, filepath.Join(dir, ".runtime", "rules", "packs"))
	draft, err := Draft(context.Background(), DraftOptions{
		RegistryDir:        filepath.Join(dir, "patches"),
		ConfigPath:         filepath.Join(dir, "localclash-intent.json"),
		SelectionPath:      filepath.Join(dir, "localclash-packs.gob"),
		OutputPath:         filepath.Join(dir, "generated", "mihomo.yaml"),
		Subscription:       filepath.Join(dir, "subscription.gob"),
		RulesCache:         filepath.Join(dir, ".runtime", "rules", "packs"),
		RuntimeProfilePath: filepath.Join(dir, "localclash-runtime.json"),
		Operations: []Operation{{
			Op:      "upsert_patch",
			PatchID: "user.direct",
			Title:   "Direct",
			OrderID: "1000.000000",
			Overlay: configplan.OverlayIntent{
				ProxyGroups: []configplan.OverlayProxyGroupIntent{{ID: "Direct", Mode: "direct"}},
			},
		}},
		Generation: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	result, err := Apply(context.Background(), ApplyOptions{
		RegistryDir:        filepath.Join(dir, "patches"),
		ConfigPath:         filepath.Join(dir, "localclash-intent.json"),
		SelectionPath:      filepath.Join(dir, "localclash-packs.gob"),
		OutputPath:         filepath.Join(dir, "generated", "mihomo.yaml"),
		Subscription:       filepath.Join(dir, "subscription.gob"),
		RulesCache:         filepath.Join(dir, ".runtime", "rules", "packs"),
		RuntimeProfilePath: filepath.Join(dir, "localclash-runtime.json"),
		BackupDir:          filepath.Join(dir, ".runtime", "backups"),
		Operations:         draft.Operations,
		BaseHashes:         draft.BaseHashes,
		BaseRegistryHash:   draft.BaseRegistryHash,
		Test:               false,
		Generation:         1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !result.Applied || result.RegistryHash == "" {
		t.Fatalf("apply result = %+v, want applied with hash", result)
	}
	if _, err := os.Stat(filepath.Join(dir, "patches", "user.direct_direct.json")); err != nil {
		t.Fatalf("patch file missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "generated", "mihomo.yaml")); err != nil {
		t.Fatalf("generated config missing: %v", err)
	}
}

func TestDraftRejectsReservedCustomSitePolicyGroupName(t *testing.T) {
	for _, name := range []string{localconfig.CustomProxySitesPolicyGroupName, localconfig.CustomDirectSitesPolicyGroupName, localconfig.CustomRejectSitesPolicyGroupName} {
		t.Run(name, func(t *testing.T) {
			_, err := Draft(context.Background(), DraftOptions{
				RegistryDir: t.TempDir(),
				Operations: []Operation{{
					Op:      "upsert_patch",
					PatchID: "user.reserved",
					OrderID: "1000.000000",
					Overlay: configplan.OverlayIntent{
						PolicyGroups: []configplan.OverlayPolicyGroupIntent{{
							ID:    name,
							Mode:  "manual",
							Exits: []string{"DIRECT"},
						}},
					},
				}},
			})
			if err == nil || !strings.Contains(err.Error(), "reserved_policy_group_name: "+name) {
				t.Fatalf("error = %v, want explicit reserved_policy_group_name", err)
			}
		})
	}
}

func TestApplyRejectsReservedCustomSitePolicyGroupName(t *testing.T) {
	for _, name := range []string{localconfig.CustomProxySitesPolicyGroupName, localconfig.CustomDirectSitesPolicyGroupName, localconfig.CustomRejectSitesPolicyGroupName} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			registry, err := Load(dir)
			if err != nil {
				t.Fatal(err)
			}
			_, err = Apply(context.Background(), ApplyOptions{
				RegistryDir:      dir,
				BaseRegistryHash: registry.Hash(""),
				BaseHashes:       map[string]string{"user.reserved": ""},
				Operations: []Operation{{
					Op:      "upsert_patch",
					PatchID: "user.reserved",
					OrderID: "1000.000000",
					Overlay: configplan.OverlayIntent{
						ProxyGroups: []configplan.OverlayProxyGroupIntent{{
							ID:   name,
							Mode: "direct",
						}},
					},
				}},
			})
			if err == nil || !strings.Contains(err.Error(), "reserved_policy_group_name: "+name) {
				t.Fatalf("error = %v, want explicit reserved_policy_group_name", err)
			}
		})
	}
}

func TestApplyResolvesCapabilityProxyGroupsViaCallback(t *testing.T) {
	dir := t.TempDir()
	writeSubscriptionGob(t, filepath.Join(dir, "subscription.gob"))
	writeTestPackIndex(t, filepath.Join(dir, ".runtime", "rules", "packs"))

	const capability = "test.capability.v1"
	operations := []Operation{{
		Op:      "upsert_patch",
		PatchID: "user.capability",
		Title:   "Capability",
		OrderID: "1000.000000",
		Overlay: configplan.OverlayIntent{
			ProxyGroups: []configplan.OverlayProxyGroupIntent{{
				ID:         "Capability-available",
				Mode:       "auto",
				Capability: capability,
			}},
		},
	}}

	draft, err := Draft(context.Background(), DraftOptions{
		RegistryDir:        filepath.Join(dir, "patches"),
		ConfigPath:         filepath.Join(dir, "localclash-intent.json"),
		SelectionPath:      filepath.Join(dir, "localclash-packs.gob"),
		OutputPath:         filepath.Join(dir, "generated", "mihomo.yaml"),
		Subscription:       filepath.Join(dir, "subscription.gob"),
		RulesCache:         filepath.Join(dir, ".runtime", "rules", "packs"),
		RuntimeProfilePath: filepath.Join(dir, "localclash-runtime.json"),
		Operations:         operations,
		Generation:         1,
	})
	if err != nil {
		t.Fatal(err)
	}

	applyOptions := func(resolve func(localconfig.Config) (map[string][]string, error)) ApplyOptions {
		return ApplyOptions{
			RegistryDir:            filepath.Join(dir, "patches"),
			ConfigPath:             filepath.Join(dir, "localclash-intent.json"),
			SelectionPath:          filepath.Join(dir, "localclash-packs.gob"),
			OutputPath:             filepath.Join(dir, "generated", "mihomo.yaml"),
			Subscription:           filepath.Join(dir, "subscription.gob"),
			RulesCache:             filepath.Join(dir, ".runtime", "rules", "packs"),
			RuntimeProfilePath:     filepath.Join(dir, "localclash-runtime.json"),
			BackupDir:              filepath.Join(dir, ".runtime", "backups"),
			Operations:             draft.Operations,
			BaseHashes:             draft.BaseHashes,
			BaseRegistryHash:       draft.BaseRegistryHash,
			Test:                   false,
			Generation:             1,
			ResolveCapabilityNodes: resolve,
		}
	}

	// A compiled patch overlay never carries selected_nodes, so without a
	// resolver a capability proxy group is unresolvable and apply must fail.
	if _, err := Apply(context.Background(), applyOptions(nil)); err == nil {
		t.Fatal("apply without ResolveCapabilityNodes should fail for a capability proxy group")
	} else if !strings.Contains(err.Error(), "unresolved capability") {
		t.Fatalf("apply error = %v, want unresolved capability", err)
	}

	// The nodes returned by the callback are the ones actually resolved, so an
	// unknown node name must surface as a resolution failure.
	if _, err := Apply(context.Background(), applyOptions(func(localconfig.Config) (map[string][]string, error) {
		return map[string][]string{capability: {"no-such-node"}}, nil
	})); err == nil {
		t.Fatal("apply should fail when a resolved capability node is missing from the subscription")
	} else if !strings.Contains(err.Error(), "no-such-node") {
		t.Fatalf("apply error = %v, want it to name the unresolved node", err)
	}

	resolverCalled := false
	result, err := Apply(context.Background(), applyOptions(func(config localconfig.Config) (map[string][]string, error) {
		resolverCalled = true
		if _, ok := config.ProxyGroups["Capability-available"]; !ok {
			t.Errorf("resolver received a config without the compiled capability group")
		}
		return map[string][]string{capability: {"SG 01"}}, nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	if !resolverCalled {
		t.Fatal("ResolveCapabilityNodes was not called")
	}
	if !result.Applied {
		t.Fatalf("apply result = %+v, want applied", result)
	}
	if _, err := os.Stat(filepath.Join(dir, "patches", "user.capability_capability.json")); err != nil {
		t.Fatalf("patch file missing: %v", err)
	}
}

func writePatchJSON(t *testing.T, path string, patch Patch) {
	t.Helper()
	data, err := json.MarshalIndent(patch, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, path, string(data))
}

func writeTestPackIndex(t *testing.T, cacheDir string) {
	t.Helper()
	if err := rules.WritePackIndex(rules.PackIndexPath(cacheDir), map[string]rules.PackCache{
		"test": {
			Version:    1,
			Source:     "test",
			Adapter:    "test",
			Renderable: true,
			Packs: []rules.Pack{{
				ID:         "Baseline",
				Name:       "Baseline",
				Target:     "AUTO",
				Renderable: true,
				Components: []rules.Component{{
					ID:         "domain",
					Behavior:   "classical",
					Format:     "yaml",
					OrderClass: "domain",
					URL:        "https://example.com/baseline.yaml",
					Path:       "./rule-packs/test/baseline.yaml",
				}},
			}},
		},
	}); err != nil {
		t.Fatal(err)
	}
}

func writeSubscriptionGob(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	gob.Register(map[string]any{})
	gob.Register([]any{})
	err = gob.NewEncoder(file).Encode(struct {
		Version int
		Data    map[string]any
		Raw     []byte
	}{
		Version: 1,
		Data: map[string]any{
			"proxies": []any{
				map[string]any{"name": "SG 01", "type": "ss", "server": "example.com", "port": 443, "cipher": "none", "password": "test"},
			},
		},
	})
	closeErr := file.Close()
	if err != nil {
		t.Fatal(err)
	}
	if closeErr != nil {
		t.Fatal(closeErr)
	}
}

func writeTestFile(t *testing.T, path string, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestMinimalUpgradePreservesUserPatches(t *testing.T) {
	for _, mode := range []string{"reapply", "refresh", "conflict"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			opts := ImportTemplateOptions{
				RegistryDir: filepath.Join(dir, "patches"), PolicyTemplatesDir: filepath.Join("..", "..", policytemplate.DefaultDir),
				PolicyTemplate: policytemplate.TemplateMinimal, ConfigPath: filepath.Join(dir, "localclash-intent.json"),
				SkipArtifactBuild: true,
			}
			writeTestFile(t, opts.ConfigPath, `{"version":4,"policy_template":"minimal","fallback_target":"DIRECT"}`)
			old := Patch{Version: PatchVersion, PatchID: "default.minimal.v1", Title: "Old minimal", Source: SourcePolicyTemplate, OrderID: "0000.000000", Status: StatusEnabled}
			user := Patch{Version: PatchVersion, PatchID: "user.office", Title: "Office", Source: SourceUser, OrderID: "1000.000000", Status: StatusEnabled}
			user.Overlay.PolicyGroups = []configplan.OverlayPolicyGroupIntent{{ID: "Office", Mode: "manual", Exits: []string{"🎯 手动选择"}}}
			if mode == "conflict" {
				user.Overlay.Packs = []configplan.OverlayPackIntent{{Source: "v2fly-dlc", Pack: "netflix", Target: "Office"}}
			}
			for _, p := range []Patch{old, user} {
				if err := writePatch(opts.RegistryDir, p); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "reapply" {
				_, err := ImportPolicyTemplate(t.Context(), opts)
				if err != nil {
					t.Fatal(err)
				}
			} else {
				_, _, err := RefreshSelectedPolicyTemplate(t.Context(), opts.RegistryDir, opts.PolicyTemplatesDir, opts.ConfigPath)
				if mode == "conflict" {
					if err == nil || !strings.Contains(err.Error(), "packs[v2fly-dlc/netflix]") {
						t.Fatalf("want conflict with user Netflix rule, got %v", err)
					}
				} else if err != nil {
					t.Fatal(err)
				}
			}
			registry, err := Load(opts.RegistryDir)
			if err != nil {
				t.Fatal(err)
			}
			if len(registry.Records) != 2 || registry.ByID[user.PatchID].SHA256 != canonicalHash(user) {
				t.Fatalf("expected one template and the unchanged user patch")
			}
			config, err := localconfig.Load(opts.ConfigPath)
			if err != nil {
				t.Fatal(err)
			}
			if mode == "conflict" {
				if registry.ByID[old.PatchID].SHA256 != canonicalHash(old) || len(config.Packs) != 0 {
					t.Fatal("conflict changed the installed template or compiled intent")
				}
				return
			}
			if config.PolicyTemplate != "minimal" || config.FallbackTarget != "DIRECT" || len(config.Packs) == 0 ||
				len(config.PolicyGroups["Office"].Exits) == 0 || len(config.PolicyGroups["🌐 代理出口"].Exits) == 0 {
				t.Fatal("minimal refresh must compile base routes and the user selector together")
			}
			for _, op := range []string{"upsert_patch", "remove_patch", "set_patch_status", "reorder_patch"} {
				_, _, _, _, err := previewOperations(registry, []Operation{{Op: op, PatchID: old.PatchID, Status: StatusDisabled}})
				if err == nil || !strings.Contains(err.Error(), "read-only") {
					t.Fatalf("base template accepted %s: %v", op, err)
				}
			}
			if _, _, _, _, err := previewOperations(registry, []Operation{{Op: "remove_patch", PatchID: user.PatchID}}); err != nil {
				t.Fatalf("user patches must remain editable: %v", err)
			}
		})
	}
}
