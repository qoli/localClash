package main

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"localclash/internal/runtimeprofile"
)

func TestProductPoolsSuspendOnMetaAndRestoreOnSmart(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("LOCALCLASH_WORKDIR", dir)
	path := filepath.Join(dir, runtimeprofile.DefaultPath)
	if err := runtimeprofile.SetPoolOptions(path, true, true); err != nil {
		t.Fatal(err)
	}
	check := func(core string, supported bool) {
		t.Helper()
		if _, err := runtimeprofile.Configure(path, "", core); err != nil {
			t.Fatal(err)
		}
		output := captureStdout(t, func() error { return run([]string{"config", "pools", "--json"}) })
		var result struct {
			Status poolConfigStatus `json:"status"`
		}
		if err := json.Unmarshal([]byte(output), &result); err != nil {
			t.Fatal(err)
		}
		if result.Status.Core != core || result.Status.Supported != supported || result.Status.Enabled != supported || !result.Status.EnhancedFilter {
			t.Fatalf("%s effective pool status: %+v", core, result.Status)
		}
	}
	check("smart", true)
	check("meta", false)
	for _, flag := range []string{"--enabled", "--enhanced-filter"} {
		if _, err := captureStdoutAllowError(t, func() error { return run([]string{"config", "pools", flag, "true", "--json"}) }); err == nil {
			t.Fatalf("Meta accepted %s", flag)
		}
	}
	check("smart", true)
}
