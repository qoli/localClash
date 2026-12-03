package poolprepare

import (
	"fmt"
	"google.golang.org/protobuf/encoding/protowire"
	"localclash/internal/poolcontract"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestChatGPTProtocolOrderingRetainsHostnameAndRelayedExits(t *testing.T) {
	var proxies []map[string]any
	for i := 0; i < 60; i++ {
		proxies = append(proxies, map[string]any{"name": fmt.Sprintf("US-%02d", i), "type": "ss", "server": fmt.Sprintf("192.0.2.%d", i+1)})
	}
	proxies = append(proxies, map[string]any{"name": "台湾 hostname", "type": "ss", "server": "taiwan.invalid"}, map[string]any{"name": "台湾 relay IP", "type": "ss", "server": "192.0.2.100"})
	input, err := poolcontract.NewInput(proxies)
	if err != nil {
		t.Fatal(err)
	}
	source, err := NewCandidateSource(input, SourceSpec{Kind: "input"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "geoip.dat")
	cidr := protowire.AppendBytes(protowire.AppendTag(nil, 1, protowire.BytesType), []byte{192, 0, 2, 0})
	cidr = protowire.AppendVarint(protowire.AppendTag(cidr, 2, protowire.VarintType), 24)
	entry := protowire.AppendString(protowire.AppendTag(nil, 1, protowire.BytesType), "US")
	entry = protowire.AppendBytes(protowire.AppendTag(entry, 2, protowire.BytesType), cidr)
	if err := os.WriteFile(path, protowire.AppendBytes(protowire.AppendTag(nil, 1, protowire.BytesType), entry), 0600); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{poolcontract.ChatGPTUSCapability, poolcontract.ChatGPTTWCapability} {
		t.Run(id, func(t *testing.T) {
			test := chatGPTTest{geoPath: path, countries: poolcontract.ChatGPTCountryOrder(id)}
			snapshot, err := source.Expand(t.Context(), SourceSpec{Kind: "input"}, nil)
			if err != nil {
				t.Fatal(err)
			}
			ordered, err := test.Order(t.Context(), snapshot.Candidates)
			if err != nil {
				t.Fatal(err)
			}
			if len(ordered) != 62 {
				t.Fatalf("ordering truncated candidates: %d", len(ordered))
			}
			if id == poolcontract.ChatGPTTWCapability && (!strings.Contains(ordered[0].Name, "台湾") || !strings.Contains(ordered[1].Name, "台湾")) {
				t.Fatalf("preferred hostname/relay were lost: %s, %s", ordered[0].Name, ordered[1].Name)
			}
			if test.geoOrder.NameHintCounts["TW"] != 2 || test.geoOrder.NameHintCounts["US"] != 60 {
				t.Fatalf("lost geography evidence: %+v", test.geoOrder)
			}
		})
	}
}
