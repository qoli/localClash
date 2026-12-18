package shadowtraffic

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"localclash/internal/poolcontract"
	"localclash/internal/poolprepare"
	"localclash/internal/smartobserve"
)

const github = "github.com"

func policy(t *testing.T) Policy {
	t.Helper()
	p, err := ReadPolicy(strings.NewReader(`{"enabled":true,"hosts":["github.com"]}`))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func event(now time.Time) string {
	e := smartobserve.Event{SchemaVersion: 1, Event: "traffic_sample", At: now, CoreVersion: "test", SourceIP: "192.0.2.5", Network: "tcp", AddressFamily: "ipv4", Destination: github, Traffic: &smartobserve.TrafficSample{
		RuntimeID: "example", BatchSequence: 1, PartCount: 1, EndpointID: strings.Repeat("a", 64), Chains: []string{"private node", poolcontract.AutomaticGroup, "app"}, Windows: []smartobserve.TrafficWindow{{Start: now.Add(-time.Second), At: now, Sequence: 1, Duration: "1s", Download: 100, Connections: 1}}}}
	b, _ := json.Marshal(e)
	return smartobserve.TrafficPrefix + string(b)
}
func TestPolicyAndDemand(t *testing.T) {
	for _, s := range []string{`{}`, `{"enabled":true,"hosts":["*.github.com"]}`, `{"enabled":true,"hosts":["github.com"],"url":"https://example.com"}`, `{"enabled":true,"hosts":["github.com"],"concurrency":3}`, `{"enabled":true,"hosts":["github.com"],"daily_bytes":1}`} {
		if _, err := ReadPolicy(strings.NewReader(s)); err == nil {
			t.Fatal(s)
		}
	}
	now := time.Now().UTC()
	p := policy(t)
	msg := event(now)
	if d, ok := p.Parse(msg, now); !ok || d.Download != 100 || d.Host != github {
		t.Fatalf("%+v", d)
	}
	for _, pair := range [][2]string{{github, "api.github.com"}, {github, "github.com.example"}, {github, "raw.githubusercontent.com"}, {poolcontract.AutomaticGroup, "DIRECT"}, {"tcp", "udp"}, {`"download":100`, `"download":0`}} {
		if _, ok := p.Parse(strings.Replace(msg, pair[0], pair[1], 1), now); ok {
			t.Fatal(pair)
		}
	}
	if _, ok := p.Parse(msg, now.Add(demandTTL)); ok {
		t.Fatal("stale")
	}
}
func TestBudgetAndRecovery(t *testing.T) {
	now := time.Date(2026, 12, 18, 1, 0, 0, 0, time.UTC)
	p := policy(t)
	p.Hosts = append(p.Hosts, "raw.githubusercontent.com")
	p.Concurrency = 2
	p.DailyBytes = maxTransfer
	s := State{Hosts: map[string]*Destination{}}
	s.prepare(p, now)
	if len(s.due(p, now)) > 0 {
		t.Fatal("idle")
	}
	for _, d := range s.Hosts {
		d.LastDemand = now
	}
	c := []Candidate{{ID: "out"}, {ID: "in", Main: true}}
	jobs := s.reserve(p, now, c)
	if len(jobs) != 1 || !jobs[0].exit.Main || len(s.due(p, now.Add(time.Minute))) != 0 {
		t.Fatal("reservation")
	}
	s.record(jobs[0], Result{At: now, Outcome: "http", Status: 429, Bytes: 160})
	p.DailyBytes = 3 * maxTransfer
	if s.Charged != 160 || len(s.due(p, now)) != 0 || len(s.due(p, now.Add(time.Minute))) != 1 || len(s.due(p, now.Add(demandTTL))) != 0 {
		t.Fatal("throttle")
	}
	d := s.Hosts[github]
	if d.next(c[1:], now.Add(confirmGap)) != nil || d.next(c[1:], now.Add(freshness)) == nil {
		t.Fatal("cooldown")
	}
	later := now.Add(time.Hour)
	for _, d := range s.Hosts {
		d.LastDemand = later
	}
	if jobs := s.reserve(p, later, c); len(jobs) != 2 || jobs[1].exit.Main {
		t.Fatal(jobs)
	}
	s.prepare(p, now.Add(24*time.Hour))
	if s.Charged != 0 {
		t.Fatal("daily rollover")
	}
}
func TestRecommendationTiming(t *testing.T) {
	now := time.Now().UTC()
	c := []Candidate{{ID: "in", Main: true}, {ID: "out"}}
	d := Destination{Quality: map[string][]Result{}}
	for i, x := range c {
		r := Result{At: now, ElapsedMS: int64(100 - i*20), Outcome: "ok"}
		d.Quality[x.ID] = []Result{r}
		if d.next(c[i:i+1], now.Add(confirmGap-time.Second)) != nil || d.next(c[i:i+1], now.Add(confirmGap)) == nil {
			t.Fatal("confirmation gap")
		}
		r.At = now.Add(confirmGap)
		d.Quality[x.ID] = append(d.Quality[x.ID], r)
	}
	at := now.Add(confirmGap)
	d.rank(c, at)
	if d.Ranking.Main.Endpoint != "in" || d.Ranking.Across.Endpoint != "out" {
		t.Fatal("ranking")
	}
	d.rank(c[:1], at.Add(10*time.Second))
	for i, test := range []struct {
		offset time.Duration
		want   string
	}{{-time.Second, "unknown"}, {time.Second, "same"}, {11 * time.Second, "different"}, {freshness, "unknown"}} {
		v := Demand{ID: string(rune('a' + i)), Start: at.Add(test.offset), At: at.Add(test.offset + time.Second), Endpoint: "out"}
		if !d.observe(v) || d.observe(v) || d.Comparisons[i].Agreement != test.want {
			t.Fatalf("%+v", d.Comparisons)
		}
	}
}
func TestCycleReservesBeforeIO(t *testing.T) {
	p := policy(t)
	dir := t.TempDir()
	id := strings.Repeat("b", 64)
	reads := 0
	w := Worker{Dir: dir, Policy: p, Inventory: func(context.Context) ([]Candidate, error) { reads++; return []Candidate{{ID: id}}, nil }}
	w.runBatch = func(_ context.Context, _, _ string, jobs []job) ([]Result, error) {
		s, err := load(dir)
		if err != nil || s.Charged != maxTransfer || len(jobs) != 1 {
			t.Fatal(err)
		}
		return nil, context.Canceled
	}
	now := time.Now().UTC()
	v, _ := p.Parse(event(now), now)
	active := map[string]time.Time{}
	if err := w.cycle(t.Context(), nil, active); err != nil || reads != 0 {
		t.Fatal("idle read")
	}
	if err := w.cycle(t.Context(), []Demand{v, v}, active); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	s, err := Report(dir, now)
	if err != nil || s.Charged != maxTransfer || len(s.Hosts[github].Comparisons) != 1 {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "state.json")
	b, _ := os.ReadFile(path)
	fi, _ := os.Stat(path)
	if fi.Mode().Perm() != 0600 || strings.Contains(string(b), "192.0.2.") || strings.Contains(string(b), "private node") {
		t.Fatal("sensitive state")
	}
	if err := os.WriteFile(path, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := w.cycle(t.Context(), []Demand{v}, active); err == nil || reads != 1 {
		t.Fatal("invalid state accepted")
	}
}

func TestCandidateJoin(t *testing.T) {
	input := poolcontract.Input{Revision: "test"}
	var proxies []any
	var members []string
	for i, n := range []string{"main", "alias", "outside", "blocked", "direct", "down"} {
		key := poolprepare.AutomaticNameKey(n)
		if i == 0 {
			members = append(members, key)
		}
		kind := "ss"
		if i == 4 {
			kind = "direct"
		}
		input.Proxies = append(input.Proxies, map[string]any{"type": kind, "name": n})
		proxies = append(proxies, map[string]any{"alias": []int{0, 0, 2, 3, 4, 5}[i], "key": key, "endpoint_id": strings.Repeat(string(rune('a'+i)), 64), "health": map[string]bool{"alive": i != 5}})
	}
	now := time.Now()
	var sample poolprepare.AutomaticSample
	b, _ := json.Marshal(map[string]any{"schema_version": 1, "revision": "test", "provider_at": now, "health_at": now, "captured_at": now, "proxies": proxies, "members": members})
	if err := json.Unmarshal(b, &sample); err != nil {
		t.Fatal(err)
	}
	got := Candidates(input, sample, map[string]bool{strings.Repeat("d", 64): true})
	if len(got) != 2 || got[0].Main == got[1].Main {
		t.Fatalf("%v %v", got, sample.Validate())
	}
}
