package poolcontract

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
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

func TestPreparedBulkProviderRejectsThirtyFloorSnapshot(t *testing.T) {
	pool, _ := Lookup(BulkCapability)
	path := filepath.Join(t.TempDir(), "bulk.yaml")
	legacy := []byte(`{"x-localclash-qualification-version":1,"proxies":[{"name":"YT/reserve old","type":"http"}]}`)
	if err := WriteFile(path, legacy); err != nil {
		t.Fatal(err)
	}
	if ready, err := PreparedProvider(pool, path); err != nil || ready {
		t.Fatalf("old thirty-floor provider reused: ready=%t error=%v", ready, err)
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
	if ready, err := PreparedProvider(pool, path); err != nil || !ready {
		t.Fatalf("current bulk provider not reusable: ready=%t error=%v", ready, err)
	}
}
