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
)

func multiPolicy(t *testing.T) Policy {
	t.Helper()
	p, err := ReadPolicy(strings.NewReader(`{"enabled":true,"hosts":["github.com","raw.githubusercontent.com"],"daily_bytes":26214400,"host_daily_bytes":{"raw.githubusercontent.com":2621440},"cross_host_experiment":true,"validate_predictions":true}`))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestCrossHostPolicyAndDemand(t *testing.T) {
	for _, doc := range []string{
		`{"enabled":true,"hosts":["github.com"],"cross_host_experiment":true}`,
		`{"enabled":true,"hosts":["raw.githubusercontent.com"],"cross_host_experiment":true}`,
		`{"enabled":true,"hosts":["github.com"],"host_daily_bytes":{"raw.githubusercontent.com":65536}}`,
		`{"enabled":true,"hosts":["github.com"],"host_daily_bytes":{"*.github.com":65536}}`,
		`{"enabled":true,"hosts":["github.com"],"host_daily_bytes":{"github.com":65535}}`,
		`{"enabled":true,"hosts":["github.com"],"daily_bytes":65536,"host_daily_bytes":{"github.com":65537}}`,
	} {
		if _, err := ReadPolicy(strings.NewReader(doc)); err == nil {
			t.Fatal(doc)
		}
	}
	p := multiPolicy(t)
	now := time.Now().UTC()
	raw := strings.Replace(event(now), gitHost, rawHost, 1)
	if v, ok := p.Parse(raw, now); !ok || v.Host != rawHost {
		t.Fatal("missing Raw demand")
	}
	if _, ok := p.Parse(strings.Replace(raw, rawHost, "images."+rawHost, 1), now); ok {
		t.Fatal("implicit subdomain")
	}
	s := State{Hosts: map[string]*Destination{}}
	s.prepare(p, now)
	s.Hosts[gitHost].LastDemand = now
	if due := s.due(p, now); len(due) != 1 || due[0] != gitHost {
		t.Fatal("Git demand triggered Raw")
	}
	if policy(t).CrossHostExperiment {
		t.Fatal("single-host policy opted in")
	}
}

func TestHostLedger(t *testing.T) {
	now := time.Date(2026, 12, 29, 0, 5, 0, 0, time.UTC)
	p := multiPolicy(t)
	s := State{Version: schema, Hosts: map[string]*Destination{}}
	s.prepare(p, now)
	if s.allowance(p, rawHost, now) != 2621440/6 || s.allowance(p, gitHost, now) != p.DailyBytes {
		t.Fatal("initial tranches")
	}
	if s.allowance(p, rawHost, now.Add(4*time.Hour)) != 2621440/3 || s.allowance(p, rawHost, now.Add(20*time.Hour)) != 2621440 {
		t.Fatal("rollover within day")
	}
	p.HostDailyBytes[rawHost] = maxTransfer
	s.Hosts[rawHost].LastDemand = now
	cs := []Candidate{{ID: "A", Main: true}, {ID: "B"}}
	j := s.reserve(p, now, cs)
	if len(j) != 1 || s.ChargedByHost[rawHost] != maxTransfer || s.Charged != maxTransfer {
		t.Fatal("first reservation")
	}
	s.record(j[0], Result{At: now, Outcome: "ok", Bytes: 19000})
	if s.ChargedByHost[rawHost] != 19000 || s.Charged != 19000 {
		t.Fatal("incorrect refund")
	}
	s.prepare(policy(t), now)
	s.prepare(p, now)
	for _, d := range s.Hosts {
		d.LastDemand = now
	}
	j = s.reserve(p, now.Add(time.Minute), cs)
	if len(j) != 1 || j[0].host != gitHost {
		t.Fatal("host cap evaded or other host blocked")
	}
	dir := t.TempDir()
	if err := s.save(dir); err != nil {
		t.Fatal(err)
	}
	resumed, err := load(dir)
	if err != nil || resumed.ChargedByHost[gitHost] != maxTransfer || resumed.ChargedByHost[rawHost] != 19000 || resumed.Charged != maxTransfer+19000 {
		t.Fatal("lost crash reservation", err)
	}
	resumed.prepare(p, now.Add(-24*time.Hour))
	if resumed.Charged != maxTransfer+19000 || len(resumed.due(p, now.Add(-24*time.Hour))) != 0 {
		t.Fatal("clock rollback")
	}
	resumed.prepare(p, now.Add(24*time.Hour))
	if resumed.Charged != 0 || len(resumed.ChargedByHost) != 0 {
		t.Fatal("UTC resets both ledgers")
	}
	for _, invalid := range []map[string]int64{{gitHost: -1}, {"unknown": 1}, {gitHost: maxTransfer, rawHost: 19001}} {
		s.ChargedByHost = invalid
		if err := s.save(dir); err != nil {
			t.Fatal(err)
		}
		if _, err := load(dir); err == nil {
			t.Fatal("bad ledger permitted")
		}
	}
	s.ChargedByHost = nil
	if err := s.save(dir); err != nil {
		t.Fatal(err)
	}
	old, err := load(dir)
	if err != nil {
		t.Fatal(err)
	}
	old.prepare(p, now)
	if old.allowance(p, rawHost, now) >= maxTransfer || old.allowance(p, gitHost, now) != p.DailyBytes-s.Charged {
		t.Fatal("legacy debit was lost")
	}
}

func trialReady(d *Destination, now time.Time) {
	d.Ranking = Ranking{At: now.Add(-time.Minute), Across: &Choice{Endpoint: "out", MeanMS: 500, Expires: now.Add(5 * time.Minute)}}
	d.observe(Demand{Host: gitHost, Endpoint: "in", ID: "sample", Start: now.Add(-time.Second), At: now})
}

func TestMultiHostTrialDeadlineAndFairness(t *testing.T) {
	for _, step := range []time.Duration{30 * time.Second, 35100 * time.Millisecond, 70 * time.Second, 71 * time.Second} {
		now := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
		s := State{Hosts: map[string]*Destination{}}
		p := multiPolicy(t)
		s.prepare(p, now)
		s.Hosts[rawHost].LastDemand = now
		d := s.Hosts[gitHost]
		trialReady(d, now)
		cs := []Candidate{{ID: "in", Main: true}, {ID: "out"}}
		first := s.reserve(p, now, cs)
		if len(first) != 1 || first[0].host != gitHost || d.Trial == nil {
			t.Fatal("missing trial")
		}
		s.record(first[0], Result{At: now, Outcome: "ok", Bytes: 7000})
		second := s.reserve(p, now.Add(step), cs)
		if len(second) != 1 {
			t.Fatal("missing second slot")
		}
		if step > 70*time.Second {
			if second[0].host != rawHost {
				t.Fatal("expired trial ahead of waiting host")
			}
			continue
		}
		if second[0].host != gitHost || second[0].exit.ID == first[0].exit.ID || d.Trial == nil || !d.Trial.Second {
			t.Fatal("lost pair", step)
		}
		s.record(second[0], Result{At: now.Add(step), Outcome: "ok", Bytes: 7010})
		next := s.reserve(p, now.Add(2*step), cs)
		if len(next) != 1 || next[0].host != rawHost || next[0].exploration.Arm != "common" || len(d.Quality) != 0 {
			t.Fatal("starvation or trial leaked")
		}
	}
}

func TestTrialNeedsBothBudgets(t *testing.T) {
	p := multiPolicy(t)
	p.Concurrency = 2
	p.DailyBytes = 2 * maxTransfer
	p.HostDailyBytes = map[string]int64{rawHost: maxTransfer}
	now := time.Date(2026, 12, 29, 23, 0, 0, 0, time.UTC)
	cs := []Candidate{{ID: "in", Main: true}, {ID: "out"}}
	s := State{Hosts: map[string]*Destination{}}
	s.prepare(p, now)
	for _, d := range s.Hosts {
		trialReady(d, now)
	}
	j := s.reserve(p, now, cs)
	if len(j) != 1 || j[0].host != gitHost || s.Hosts[gitHost].Trial == nil {
		t.Fatal("concurrent job took second slot")
	}
	s.record(j[0], Result{At: now, Outcome: "ok", Bytes: maxTransfer})
	j = s.reserve(p, now.Add(30*time.Second), cs)
	if len(j) != 1 || j[0].host != gitHost || !s.Hosts[gitHost].Trial.Second {
		t.Fatal("missing second slot")
	}
	s = State{Hosts: map[string]*Destination{}}
	s.prepare(p, now)
	trialReady(s.Hosts[rawHost], now)
	j = s.reserve(p, now, cs)
	if len(j) != 1 || j[0].host != rawHost || s.Hosts[rawHost].Trial != nil || j[0].exploration == nil {
		t.Fatal("host could not afford validation")
	}
}

func TestOnlyFreshSamePoolEvidenceCanGuideRaw(t *testing.T) {
	p := multiPolicy(t)
	now := time.Now().UTC()
	s := State{Hosts: map[string]*Destination{}}
	s.prepare(p, now)
	g, d := s.Hosts[gitHost], s.Hosts[rawHost]
	cs := []Candidate{{ID: "base", Main: true}, {ID: "good", Main: true}, {ID: "old", Main: true}, {ID: "future", Main: true}, {ID: "outside"}, {ID: "failed", Main: true}, {ID: "cool", Main: true}, {ID: "recent", Main: true}, {ID: "actual", Main: true}}
	for _, c := range cs[1:] {
		g.Quality[c.ID] = []Result{{Outcome: "ok", At: now.Add(-time.Minute)}}
	}
	g.Quality["old"][0].At = now.Add(-freshness)
	g.Quality["future"][0].At = now.Add(time.Second)
	g.Quality["failed"] = append(g.Quality["failed"], Result{At: now.Add(-time.Second), Outcome: "tls"})
	g.Cooldown = map[string]time.Time{"cool": now.Add(time.Minute)}
	d.Quality["recent"] = []Result{{At: now.Add(-time.Second), Outcome: "timeout"}}
	d.Comparisons = []Comparison{{Actual: "actual"}}
	base := d.next(cs, now)
	c, x := d.explore(cs, base, g, now, true)
	if c.ID != "good" || x.Arm != "guided" || x.Eligible != 6 || x.WithGit != 1 || x.GitAt == nil || !x.Main {
		t.Fatalf("wrong cohort %+v / %+v", c, x)
	}
	other, y := d.explore(cs, base, g, now, false)
	if !other.Main || y.Arm != "control" || y.WithGit != x.WithGit || y.Eligible != x.Eligible {
		t.Fatal("unmatched control")
	}
	for _, tc := range []struct {
		cs []Candidate
		g  *Destination
	}{{cs, nil}, {cs[:1], g}, {cs[1:2], g}} {
		got, cohort := d.explore(tc.cs, &tc.cs[0], tc.g, now, true)
		if got.ID != tc.cs[0].ID || cohort.Arm != "common" {
			t.Fatal("fake experiment opportunity")
		}
	}
	if d.rank(cs, now).Scored != 0 || d.Ranking.Across != nil {
		t.Fatal("imported a Git score")
	}
}

func TestExplorationAssignmentSurvivesRestart(t *testing.T) {
	p := multiPolicy(t)
	now := time.Date(2026, 12, 29, 22, 0, 0, 0, time.UTC)
	s := State{Version: schema, Hosts: map[string]*Destination{}}
	s.prepare(p, now)
	s.Hosts[rawHost].LastDemand = now
	s.Hosts[gitHost].Quality["git"] = []Result{{Outcome: "ok", At: now.Add(-14 * time.Minute)}}
	cs := []Candidate{{ID: "git", Main: true}, {ID: "other", Main: true}, {ID: "outside"}}
	first := s.reserve(p, now, cs)[0]
	if first.exploration == nil || first.exploration.Arm == "common" || first.host != rawHost {
		t.Fatal("missing assignment")
	}
	s.record(first, Result{At: now, Outcome: "ok", Bytes: 24000})
	if s.Hosts[rawHost].rank(cs, now).Scored != 0 {
		t.Fatal("single success counted")
	}
	dir := t.TempDir()
	if err := s.save(dir); err != nil {
		t.Fatal(err)
	}
	r, err := load(dir)
	if err != nil {
		t.Fatal(err)
	}
	at := now.Add(confirmGap)
	second := r.reserve(p, at, cs)[0]
	if second.exit.ID != first.exit.ID || second.exploration == nil || second.exploration.FirstAttempt != 1 || second.exploration.Arm != first.exploration.Arm || !second.exploration.Started.Equal(first.exploration.Started) {
		t.Fatal("confirmation drift")
	}
	r.record(second, Result{At: at, Outcome: "ok", Bytes: 23800})
	cov := r.Hosts[rawHost].rank(cs, at)
	if cov.Eligible != 3 || cov.MainEligible != 2 || cov.Scored != 1 || cov.MainScored != 1 || cov.ByArm[first.exploration.Arm] != 1 {
		t.Fatalf("bad coverage %+v", cov)
	}
	if r.Hosts[rawHost].rank(cs, now.Add(freshness)).Scored != 0 {
		t.Fatal("expired score counted")
	}
	// The second success can itself be refreshed after the first expires.
	// That maintenance probe is not a second conversion for the same arm.
	refresh := now.Add(freshness)
	r.Hosts[rawHost].LastDemand = refresh
	third := r.reserve(p, refresh, cs)[0]
	if third.exit.ID != first.exit.ID || third.exploration != nil {
		t.Fatal("rolling renewal re-used the original experiment")
	}
	r.record(third, Result{At: refresh, Outcome: "ok", Bytes: 23400})
	if c := r.Hosts[rawHost].rank(cs, refresh); c.Scored != 1 || len(c.ByArm) != 0 {
		t.Fatal("duplicate arm credit")
	}
}

func TestInterruptedExplorationHistory(t *testing.T) {
	p := multiPolicy(t)
	dir := t.TempDir()
	w := Worker{Dir: dir, Policy: p, Inventory: func(context.Context) ([]Candidate, error) { return []Candidate{{ID: "a", Main: true}}, nil }}
	w.runBatch = func(context.Context, string, string, []job) ([]Result, error) { return nil, context.Canceled }
	now := time.Now().UTC()
	err := w.cycle(t.Context(), []Demand{{ID: "sample", At: now, Start: now.Add(-time.Second), Host: rawHost}}, map[string]time.Time{})
	if !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	files, _ := filepath.Glob(filepath.Join(dir, "history", "*.jsonl"))
	var events []Entry
	for _, path := range files {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
			var e Entry
			if err := json.Unmarshal([]byte(line), &e); err != nil {
				t.Fatal(err)
			}
			if e.Exploration != nil {
				events = append(events, e)
			}
		}
	}
	if len(events) != 2 || events[0].Event != "reserved" || events[1].Event != "interrupted" || events[0].Exploration.Arm != "common" || events[1].Exploration.FirstAttempt != events[0].Attempt {
		t.Fatal("lost precommit")
	}
	s, err := load(dir)
	if err != nil || s.Charged != maxTransfer || s.ChargedByHost[rawHost] != maxTransfer {
		t.Fatal("lost prepaid traffic", err)
	}
}

func TestInterruptedConfirmationRetainsCostAndAssignment(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	p := multiPolicy(t)
	s := State{Version: schema, Hosts: map[string]*Destination{}}
	s.prepare(p, now)
	s.Hosts[rawHost].LastDemand = now
	cs := []Candidate{{ID: "raw", Main: true}}
	first := s.reserve(p, now, cs)[0]
	s.record(first, Result{At: now, Outcome: "ok", Bytes: 27000})
	// Prepaid confirmation with no result before a worker restart.
	at := now.Add(confirmGap)
	lost := s.reserve(p, at, cs)[0]
	if lost.exploration == nil || lost.exploration != first.exploration {
		t.Fatal("lost original allocation before interruption")
	}
	dir := t.TempDir()
	if err := s.save(dir); err != nil {
		t.Fatal(err)
	}
	restored, err := load(dir)
	if err != nil {
		t.Fatal(err)
	}
	at = at.Add(time.Minute)
	restored.prepare(p, at)
	d := restored.Hosts[rawHost]
	d.LastDemand = at
	retry := restored.reserve(p, at, cs)[0]
	if x := retry.exploration; x == nil || x.FirstAttempt != 1 || !x.Started.Equal(now) || d.Attempts != 3 {
		t.Fatal("retry started another cohort")
	}
	restored.record(retry, Result{At: at, Outcome: "ok", Bytes: 28000})
	if restored.Charged != maxTransfer+55000 || restored.ChargedByHost[rawHost] != restored.Charged {
		t.Fatal("unmeasured confirmation was refunded")
	}
	if c := d.rank(cs, at); c.Scored != 1 || c.ByArm["common"] != 1 {
		t.Fatal("expected one confirmed score")
	}
}

func TestSustainedMultiHostDemand(t *testing.T) {
	// Over a whole UTC day Raw must wait for each new tranche without
	// spending an extra slot, starving Git, or counting confirmations twice.
	p := multiPolicy(t)
	p.ValidatePredictions = false
	start := time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC)
	s := State{Hosts: map[string]*Destination{}}
	cs := make([]Candidate, 64)
	for i := range cs {
		cs[i] = Candidate{ID: string(rune('a' + i)), Main: i%2 == 0}
	}
	var rawPerTranche [6]int
	var initial, confirmed int
	var lastGit time.Time
	for now := start; now.Before(start.Add(24 * time.Hour)); now = now.Add(35 * time.Second) {
		s.prepare(p, now)
		for _, d := range s.Hosts {
			d.LastDemand = now
		}
		jobs := s.reserve(p, now, cs)
		if len(jobs) != 1 {
			t.Fatalf("expected one normal slot at %v, got %d", now, len(jobs))
		}
		j := jobs[0]
		if s.Charged > p.DailyBytes || s.ChargedByHost[rawHost] > p.HostDailyBytes[rawHost]*int64(now.Hour()/4+1)/6 {
			t.Fatal("prepayment exceeded released budget")
		}
		n := int64(6000)
		if j.host == rawHost {
			n = 27000
			rawPerTranche[now.Hour()/4]++
			if x := j.exploration; x != nil {
				if x.FirstAttempt == s.Hosts[rawHost].Attempts {
					initial++
				} else {
					confirmed++
				}
			}
		} else {
			if !lastGit.IsZero() && now.Sub(lastGit) > 70*time.Second {
				t.Fatal("waiting Git skipped")
			}
			lastGit = now
		}
		s.record(j, Result{At: now.Add(time.Second), Outcome: "ok", Bytes: n})
		if s.Charged != s.ChargedByHost[gitHost]+s.ChargedByHost[rawHost] {
			t.Fatal("ledger imbalance")
		}
	}
	for _, n := range rawPerTranche {
		if n == 0 {
			t.Fatal("unused release", rawPerTranche)
		}
	}
	if confirmed == 0 || confirmed > initial || p.HostDailyBytes[rawHost]-s.ChargedByHost[rawHost] >= maxTransfer {
		t.Fatal("unexpected spend or confirmation count", rawPerTranche, initial, confirmed)
	}
}

func TestBlockedRandomizationByPool(t *testing.T) {
	now := time.Date(2026, 12, 30, 9, 0, 0, 0, time.UTC)
	p := multiPolicy(t)
	s := State{Version: schema, Hosts: map[string]*Destination{}}
	s.prepare(p, now)
	g, d := s.Hosts[gitHost], s.Hosts[rawHost]
	cs := []Candidate{{ID: "in", Main: true}, {ID: "in-alt", Main: true}, {ID: "out"}, {ID: "out-alt"}}
	g.Quality["in"] = []Result{{At: now, Outcome: "ok"}}
	g.Quality["out"] = []Result{{At: now, Outcome: "ok"}}
	_, a := d.explore(cs, &cs[0], g, now, true)
	_, b := d.explore(cs, &cs[2], g, now.Add(time.Minute), false)
	if a.Arm != "guided" || b.Arm != "control" || a.BlockStart == nil || b.BlockStart == nil || len(d.OpenBlocks) != 2 {
		t.Fatal("independent strata")
	}
	_, empty := d.explore(cs, &cs[0], nil, now.Add(2*time.Minute), true)
	if empty.Arm != "common" || empty.BlockStart != nil || len(d.OpenBlocks) != 2 {
		t.Fatal("no-signal selection consumed a slot")
	}
	dir := t.TempDir()
	if err := s.save(dir); err != nil {
		t.Fatal(err)
	}
	q, err := load(dir)
	if err != nil {
		t.Fatal(err)
	}
	q.prepare(p, now.Add(3*time.Minute))
	g, d = q.Hosts[gitHost], q.Hosts[rawHost]
	_, c := d.explore(cs, &cs[0], g, now.Add(4*time.Minute), true)
	_, e := d.explore(cs, &cs[2], g, now.Add(5*time.Minute), false)
	if c.Arm != "control" || e.Arm != "guided" || !c.BlockStart.Equal(a.Started) || !e.BlockStart.Equal(b.Started) || len(d.OpenBlocks) != 0 {
		t.Fatal("lost balanced assignments across restart")
	}
	d.explore(cs, &cs[0], g, now.Add(6*time.Minute), true)
	q.prepare(p, now.Add(24*time.Hour))
	if len(d.OpenBlocks) != 0 {
		t.Fatal("block crossed UTC day")
	}
	d.assign(&Exploration{Started: now.Add(25 * time.Hour), Main: false}, true)
	p.CrossHostExperiment = false
	q.prepare(p, now.Add(25*time.Hour))
	if len(d.OpenBlocks) != 0 {
		t.Fatal("disabled experiment retained pending allocation")
	}
}
