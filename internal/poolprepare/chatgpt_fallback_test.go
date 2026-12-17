package poolprepare

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
	"localclash/internal/capability"
	"localclash/internal/poolcontract"
)

func TestChatGPTZeroPassGeoDelivery(t *testing.T) {
	dir := t.TempDir()
	var db []byte
	for i, country := range []string{"US", "TW"} {
		cidr := protowire.AppendBytes(protowire.AppendTag(nil, 1, protowire.BytesType), []byte{192, 0, byte(i + 1), 0})
		cidr = protowire.AppendVarint(protowire.AppendTag(cidr, 2, protowire.VarintType), 24)
		entry := protowire.AppendString(protowire.AppendTag(nil, 1, protowire.BytesType), country)
		entry = protowire.AppendBytes(protowire.AppendTag(entry, 2, protowire.BytesType), cidr)
		db = protowire.AppendBytes(protowire.AppendTag(db, 1, protowire.BytesType), entry)
	}
	if err := os.WriteFile(filepath.Join(dir, "geoip.dat"), db, 0600); err != nil {
		t.Fatal(err)
	}
	input, err := poolcontract.NewInput([]map[string]any{
		{"name": "TW label", "type": "ss", "server": "192.0.1.1"},
		{"name": "alias", "type": "ss", "server": "192.0.1.1"},
		{"name": "other", "type": "ss", "server": "192.0.1.2"},
		{"name": "US label", "type": "ss", "server": "192.0.2.1"},
		{"name": "US hostname", "type": "ss", "server": "example.invalid"},
		{"name": "helper", "type": "ss", "server": "192.0.1.3"},
		{"name": "relay", "type": "ss", "server": "192.0.2.2", "dialer-proxy": "helper"},
	})
	if err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string][]string{
		poolcontract.ChatGPTUSCapability: {"TW label", "alias", "other"},
		poolcontract.ChatGPTTWCapability: {"US label", "relay"},
	} {
		pool, _ := poolcontract.Lookup(id)
		for _, enhanced := range []bool{true, false} {
			results, err := Prepare(t.Context(), input, []poolcontract.Pool{pool}, Options{RuntimeDir: dir, EnhancedFilter: enhanced, Budget: Budget{Duration: time.Nanosecond}})
			if err != nil {
				t.Fatal(err)
			}
			r := results[0]
			if !slices.Equal(r.Qualified, want) || r.Selection.FallbackCount != len(want) || r.Selection.SelectedCount != len(want) || r.ObservedQualifiedCount != 0 || r.Selection.QualifiedCount != 0 || r.Selection.Stage != "geoip_fallback" {
				t.Fatalf("%s: %v %+v", id, r.Qualified, r.Selection)
			}
			proxies, err := poolcontract.ReadProviderProxies(r.SnapshotPath)
			if err != nil || len(proxies) != len(want) {
				t.Fatalf("published %v, %v", proxies, err)
			}
			for i, p := range proxies {
				if p["name"] != want[i] || p[poolcontract.StatsigCountryKey] != "" {
					t.Fatalf("incorrect fallback metadata: %v", p)
				}
			}
			chat := chatGPTTest{countries: poolcontract.ChatGPTCountryOrder(id)}
			passed := capability.Result{Qualified: []string{"fresh"}, Selection: &capability.SelectionDecision{Action: capability.Publish}}
			if err := chat.geoFallback(&passed, &Source{}, pool, r.SnapshotPath); err != nil || !passed.ShouldPublish() || !slices.Equal(passed.Qualified, []string{"fresh"}) || passed.Selection.FallbackCount != 0 {
				t.Fatalf("fresh passes must take precedence: %+v %v", passed, err)
			}
			empty := capability.Result{Selection: &capability.SelectionDecision{Action: capability.Publish}}
			if err := chat.geoFallback(&empty, &Source{}, pool, r.SnapshotPath); err != nil || empty.ShouldPublish() {
				t.Fatalf("lost prior provider: %+v %v", empty, err)
			}
		}
	}
}
