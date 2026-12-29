package smartobserve

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"localclash/internal/poolcontract"
	"localclash/internal/poolprepare"
)

func TestPoolReplayUsesFutureResponsesAndMatchedBoundaries(t *testing.T) {
	at := time.Date(2026, 12, 16, 14, 30, 0, 0, time.UTC)
	dir := t.TempDir()
	sampleFile := filepath.Join(dir, "samples.jsonl")
	f, err := os.Create(sampleFile)
	if err != nil {
		t.Fatal(err)
	}
	enc := json.NewEncoder(f)
	exit := func(i int) string { return fmt.Sprintf("[exit]-%03d", i) }
	// A healthy, slow exit would be outside a cap of 128 without a reserve.
	// A malformed health history cannot buy a place regardless of past volume.
	for _, when := range []time.Time{at.Add(-time.Minute), at, at.Add(time.Minute), at.Add(2 * time.Minute)} {
		var proxies []map[string]any
		var members []string
		for i := 0; i < 166; i++ {
			key := poolprepare.AutomaticNameKey(exit(i))
			row := map[string]any{"key": key, "alias": i, "endpoint_id": fmt.Sprintf("%064x", i+1),
				"weight": 1, "health": map[string]any{"alive": i != 165, "history": []any{map[string]any{"time": when.Add(-time.Second * 15), "delay": i + 1}}}}
			if i == 162 || i == 165 {
				row["delivery"] = map[string]any{"tcp": 3, "bytes": 10000, "destinations": 2}
			}
			if i != 164 {
				members = append(members, key)
			}
			proxies = append(proxies, row)
		}
		if err := enc.Encode(map[string]any{"schema_version": 1, "provider_at": when, "health_at": when, "captured_at": when.Add(6 * time.Second), "members": members, "proxies": proxies, "revision": "v", "weights_loaded": true}); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	const update = "[Provider] localclash-qualified-auto's content update"
	record := func(file string, sec int, msg string) {
		writeArchive(t, dir, "mihomo-"+file+".jsonl", map[string]any{"kind": "log", "message": msg, "received_at": at.Add(time.Duration(sec) * time.Second)})
	}
	for _, sec := range []int{0, 60, 120} {
		record("main", sec, update)
	}
	record("main", 13, strings.Replace(update, "-auto", "-auto-other", 1))
	writeArchive(t, dir, "mihomo-main.jsonl", map[string]any{"kind": "gap", "received_at": at.Add(70 * time.Second)})
	tcp := func(ready, seq, idx int, reason string) string {
		return fmt.Sprintf("[SmartTiming] phase=[first-read] trace=[%x-%x] group=[%s] node=[%s] target=[service] error=[%s]", at.Add(time.Duration(ready)*time.Second).UnixNano(), seq, poolcontract.AutomaticGroup, exit(idx), reason)
	}
	record("tcp", 12, tcp(12, 1, 161, "none"))
	record("tcp", 13, tcp(12, 1, 161, "none")) // duplicate trace
	record("tcp", 14, tcp(14, 2, 162, "none")) // protected
	record("tcp", 14, tcp(4, 3, 161, "none"))  // started before capture
	record("tcp", 18, tcp(18, 4, 164, "none")) // outside actual
	record("tcp", 19, tcp(19, 5, 165, "none")) // outside current simulated baseline
	record("tcp", 20, tcp(20, 6, 161, "EOF"))
	record("tcp", 21, tcp(21, 7, 150, "none"))
	record("tcp", 58, tcp(58, 8, 150, "none")) // guard band
	record("tcp", 80, tcp(80, 9, 150, "none")) // gapped window
	udp := func(event, id string, sec, n int) {
		body, _ := json.Marshal(map[string]any{"event": event, "schema_version": 1, "at": at.Add(time.Duration(sec) * time.Second), "network": "udp", "group": poolcontract.AutomaticGroup, "node": exit(161), "flow_id": id, "downloaded_bytes": n})
		record(event, sec, Prefix+string(body))
	}
	udp("first_reply", "replied", 37, 7)
	udp("association_opened", "replied", 32, 0)
	udp("association_opened", "silent", 29, 0)
	udp("first_reply", "silent", 36, 0)
	udp("first_reply", "orphan", 43, 144)
	report, err := ReplayPools(dir, sampleFile, time.Second, 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if report.Rounds != 1 || report.DurationMS != 51000 || report.Samples != 4 || report.TCP != 3 || report.UDP != 1 || report.Unknown != 1 || report.Mismatch != 1 || report.Overlap != 164 || report.Actual != 165 || report.Skipped["archive_gap"] != 1 || report.Skipped["missing_next_publication"] != 1 || report.Skipped["warmup"] != 1 {
		t.Fatalf("bad coverage: %+v", report)
	}
	if len(report.Cases) != 15 || report.Cases[0].HistorySlots != 24 {
		t.Fatal(report.Cases)
	}
	if report.Bounded != 1 || report.KnownCF != 0 || report.MissingCF != 0 || report.Cases[0].Selected != 164 {
		t.Fatal("under-filled sample admitted unpublished exits")
	}
	for _, c := range report.Cases {
		miss := map[int]int{200: 0, 160: 2, 128: 3, 120: 3, 96: 3, 80: 3, 64: 3}[c.Limit]
		if c.Retained != 4-miss || c.MissedTCP+c.MissedUDP != miss || c.Proven != 1 || c.PeakExcluded != miss {
			t.Fatalf("cap %d history %d: %+v", c.Limit, c.HistorySlots, c)
		}
		want := 1
		if c.Limit == 200 {
			want = 0
		}
		if c.Reserved != want || c.Promoted != want || c.PromotedDeliveries != want {
			t.Fatalf("history coverage: %+v", c)
		}
		// Exit 165 served one request in the recorded pool but no longer
		// passes the simulated health gate. Even the baseline must count it.
		if c.Recorded.Retained != c.Retained || c.Recorded.MissedTCP != c.MissedTCP+1 ||
			c.Recorded.MissedUDP != c.MissedUDP || c.Recorded.Promoted != want ||
			c.Recorded.Retained+c.Recorded.MissedTCP+c.Recorded.MissedUDP != 5 {
			t.Fatalf("recorded coverage lost the baseline mismatch: %+v", c)
		}
	}
	data, _ := json.Marshal(report)
	if strings.Contains(string(data), "[exit]") || strings.Contains(string(data), poolprepare.AutomaticNameKey(exit(161))) {
		t.Fatal("nonaggregate output")
	}
}

func TestPoolReplayRejectsUnusableInput(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "input.jsonl")
	for _, text := range []string{"", "{", "{}", `{"schema_version":2}`} {
		if err := os.WriteFile(path, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := ReplayPools(dir, path, time.Second, 3*time.Second); err == nil {
			t.Fatalf("accepted %q", text)
		}
	}
	e := poolEvidence{}
	at := time.Now()
	sample := poolprepare.AutomaticSample{ProviderAt: at, HealthAt: at, CapturedAt: at}
	if _, _, why := e.window(sample, time.Second); why != "unconfirmed_publication" {
		t.Fatal(why)
	}
	e.updates = []time.Time{at, at.Add(time.Minute)}
	sample.HealthAt = at.Add(6 * time.Second)
	if _, _, why := e.window(sample, time.Second); why != "late_inventory" {
		t.Fatal(why)
	}
}
