package poolcontract

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"localclash/internal/capability"
)

func TestBulkBootstrapPreservesEverySelectableExit(t *testing.T) {
	for _, count := range []int{0, 1, 12, 40, 60} {
		var input Input
		var names []string
		for i := range count {
			name := fmt.Sprintf("exit %02d", i)
			names = append(names, name)
			input.Proxies = append(input.Proxies, map[string]any{"name": name, "type": "http"})
		}
		result := BulkSeed(names)
		if !slices.Equal(result.Qualified, names) || result.QualifiedCount != count || result.BulkQuality.Reserves != count || result.ObservedQualifiedCount != 0 {
			t.Fatalf("bootstrap changed the universe or fabricated measurements: %+v", result)
		}
		if result.Phase != capability.PhaseBootstrap || result.BulkQuality.UsedAllFallback || result.Selection.Reason != "awaiting_enhanced_probe" || result.Selection.FallbackCount != 0 {
			t.Fatalf("unmeasured bootstrap was reported as a failed qualification: %+v", result)
		}
		pool, _ := Lookup(BulkCapability)
		data, published, err := ResultProviderData(pool, input, result)
		if err != nil {
			t.Fatal(err)
		}
		if count == 0 {
			if !slices.Equal(published, []string{RejectName}) {
				t.Fatal("no candidates must remain an explicit reject")
			}
			continue
		}
		if len(published) != count {
			t.Fatalf("bootstrap membership = %d, want %d", len(published), count)
		}
		for i, name := range published {
			if name != "YT/reserve "+names[i] || input.Proxies[i]["name"] != names[i] || !strings.Contains(string(data), name) {
				t.Fatal("wrong name or input mutation", name)
			}
		}
	}
}

func TestPreparedBulkProviderRejectsPreSamplingSnapshots(t *testing.T) {
	pool, _ := Lookup(BulkCapability)
	path := filepath.Join(t.TempDir(), "bulk.yaml")
	for _, version := range []int{1, 2, 3, 4} {
		legacy := []byte(fmt.Sprintf(`{"x-localclash-qualification-version":%d,"proxies":[{"name":"YT/reserve old","type":"http"}]}`, version))
		if err := WriteFile(path, legacy); err != nil {
			t.Fatal(err)
		}
		if ready, err := PreparedProvider(pool, path); err != nil || ready {
			t.Fatalf("pre-sampling v%d provider reused: ready=%t error=%v", version, ready, err)
		}
	}
	input, err := NewInput([]map[string]any{{"name": "exit", "type": "http"}})
	if err != nil {
		t.Fatal(err)
	}
	data, _, err := ResultProviderData(pool, input, BulkSeed([]string{"exit"}))
	if err != nil {
		t.Fatal(err)
	}
	if err := WriteFile(path, data); err != nil {
		t.Fatal(err)
	}
	if ready, err := PreparedProvider(pool, path); err != nil || ready {
		t.Fatalf("unmeasured bootstrap reused as qualification: ready=%t error=%v", ready, err)
	}
	measured := capability.Result{Phase: capability.PhaseQualification, Qualified: []string{"exit"}, BulkTiers: map[string]string{"exit": "HD"}}
	data, _, err = ResultProviderData(pool, input, measured)
	if err != nil {
		t.Fatal(err)
	}
	if err := WriteFile(path, data); err != nil {
		t.Fatal(err)
	}
	if ready, err := PreparedProvider(pool, path); err != nil || !ready {
		t.Fatalf("current measured bulk provider not reusable: ready=%t error=%v", ready, err)
	}
}
