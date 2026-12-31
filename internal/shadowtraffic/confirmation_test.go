package shadowtraffic

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func (s *State) reserve(p Policy, now time.Time, cs []Candidate) []job {
	jobs, _ := s.reserveBatch(p, now, cs)
	return jobs
}

func confirmationCase(t *testing.T) (Policy, State, time.Time, []Candidate) {
	t.Helper()
	p, err := ReadPolicy(strings.NewReader(`{"enabled":true,"hosts":["github.com","raw.githubusercontent.com"],"prioritize_confirmations":true}`))
	if err != nil || !p.PrioritizeConfirmations || multiPolicy(t).PrioritizeConfirmations {
		t.Fatal("confirmation priority must be opt-in", err)
	}
	now := time.Date(2026, 12, 31, 21, 0, 0, 0, time.UTC)
	s := State{Version: schema, Hosts: map[string]*Destination{}}
	s.prepare(p, now)
	s.Hosts[rawHost].LastDemand = now
	return p, s, now, []Candidate{{ID: "in", Main: true}, {ID: "out"}, {ID: "more", Main: true}}
}

func TestFirstMeasurementNeedsAConfirmationWindow(t *testing.T) {
	for _, tc := range []struct {
		interval int
		left     time.Duration
		admit    bool
	}{
		{30, 200 * time.Second, false}, {30, 210 * time.Second, false},
		{30, 211 * time.Second, true}, {300, 305 * time.Second, false},
		{300, 306 * time.Second, true}, {600, demandTTL, false},
	} {
		p, s, now, cs := confirmationCase(t)
		p.IntervalSeconds = tc.interval
		d := s.Hosts[rawHost]
		d.LastDemand = now.Add(tc.left - demandTTL)
		jobs, decisions := s.reserveBatch(p, now, cs)
		if (len(jobs) == 1) != tc.admit || decisions[rawHost].DemandLeftMS != tc.left.Milliseconds() {
			t.Fatalf("%+v: %+v", tc, decisions[rawHost])
		}
		if !tc.admit {
			if s.Charged != 0 || d.Attempts != 0 || decisions[rawHost].Action != "wait_window" {
				t.Fatal("skipped opportunity consumed budget or assignment")
			}
			d.LastDemand = now
			p.IntervalSeconds = 30
			jobs = s.reserve(p, now, cs)
		}
		if len(jobs) != 1 || jobs[0].exploration.Arm != "independent" || jobs[0].exploration.FirstAttempt != 1 {
			t.Fatal("missing independent assignment")
		}
	}
}

func TestConfirmationCreditAndRecovery(t *testing.T) {
	for _, hostCap := range []bool{false, true} {
		p, s, now, cs := confirmationCase(t)
		if hostCap {
			p.HostDailyBytes = map[string]int64{rawHost: 3 * maxTransfer}
		} else {
			p.DailyBytes = 3 * maxTransfer
		}
		first := s.reserve(p, now, cs)[0]
		s.record(first, Result{At: now.Add(2 * time.Second), Outcome: "ok", Bytes: 20000})
		// This leaves more than two physical slots. One is protected for
		// Raw, leaving less than the two required for a new first attempt.
		dir := t.TempDir()
		if err := s.save(dir); err != nil {
			t.Fatal(err)
		}
		r, err := load(dir)
		if err != nil {
			t.Fatal(err)
		}
		jobs, log := r.reserveBatch(p, now.Add(30*time.Second), cs)
		if len(jobs) > 0 || log[rawHost].Action != "wait_budget" || log[rawHost].Pending != 1 || r.Charged != 20000 {
			t.Fatalf("hold lost or charged: %+v", log[rawHost])
		}
		r.Hosts[gitHost].LastDemand = now
		jobs, log = r.reserveBatch(p, now.Add(time.Minute), cs)
		if hostCap {
			if len(jobs) != 1 || jobs[0].host != gitHost {
				t.Fatal("host-only limit leaked into Git")
			}
			r.record(jobs[0], Result{At: now.Add(time.Minute), Outcome: "timeout", Bytes: 100})
		} else if len(jobs) != 0 || log[gitHost].Action != "wait_budget" {
			t.Fatal("Git spent Raw's global hold")
		}
		r.Hosts[gitHost].LastDemand = time.Time{}
		if len(r.reserve(p, now.Add(201*time.Second), cs)) != 0 {
			t.Fatal("gap measured from start")
		}
		at := now.Add(202 * time.Second)
		jobs, log = r.reserveBatch(p, at, cs)
		if len(jobs) != 1 || jobs[0].exit.ID != first.exit.ID || log[rawHost].Action != "confirm" || !jobs[0].exploration.Started.Equal(now) {
			t.Fatal("confirmation was not paid from the hold")
		}
		r.record(jobs[0], Result{At: at, Outcome: "ok", Bytes: 21000})
		if r.ChargedByHost[rawHost] != 41000 || r.Hosts[rawHost].rank(cs, at).Scored != 1 || r.Hosts[rawHost].confirmations(cs, at, 30*time.Second).decision.Pending != 0 {
			t.Fatal("completed pair left a debit or a hold")
		}
	}
}

func TestConfirmationDeadlineBeatsPoolAndHostRotation(t *testing.T) {
	for _, tc := range []struct {
		remaining int
		age       int
		pending   int
		want      string
	}{
		{25, 220, 1, rawHost}, {36, 220, 1, gitHost}, {65, 220, 2, rawHost},
		{500, 880, 1, rawHost}, {25, 199, 1, gitHost}, {500, 900, 1, gitHost},
	} {
		p, s, now, cs := confirmationCase(t)
		d := s.Hosts[rawHost]
		d.LastAttempt = now.Add(-time.Minute)
		d.LastDemand = now.Add(time.Duration(tc.remaining)*time.Second - demandTTL)
		s.Hosts[gitHost].LastDemand = now
		d.Quality["out"] = []Result{{At: now.Add(-time.Duration(tc.age) * time.Second), Outcome: "ok"}}
		if tc.pending == 2 {
			d.Quality["in"] = []Result{{At: now.Add(-confirmGap), Outcome: "ok"}}
		}
		jobs, log := s.reserveBatch(p, now, cs)
		if len(jobs) != 1 || jobs[0].host != tc.want || (tc.want == rawHost && (jobs[0].exit.ID != "out" || !log[rawHost].Urgent)) {
			t.Fatalf("%+v, jobs=%+v, decision=%+v", tc, jobs, log[rawHost])
		}
	}
}

func TestConfirmationHoldsReleaseWithoutTraffic(t *testing.T) {
	for _, why := range []string{"failed", "expired", "unavailable", "cooled", "paused", "no_demand", "too_late", "already_scored", "future"} {
		t.Run(why, func(t *testing.T) {
			p, s, now, cs := confirmationCase(t)
			p.DailyBytes = 2 * maxTransfer
			s.Hosts[gitHost].LastDemand = now
			d := s.Hosts[rawHost]
			last := Result{At: now.Add(-time.Minute), Outcome: "ok"}
			id := "out"
			switch why {
			case "failed":
				last.Outcome = "tls"
			case "expired":
				last.At = now.Add(-freshness)
			case "unavailable":
				id = "gone"
			case "cooled":
				d.Cooldown = map[string]time.Time{id: now.Add(time.Minute)}
			case "paused":
				d.PausedUntil = now.Add(time.Hour)
			case "no_demand":
				d.LastDemand = now.Add(-demandTTL)
			case "too_late":
				d.LastDemand = now.Add(-demandTTL + 140*time.Second)
			case "already_scored":
				d.Quality[id] = []Result{{At: last.At.Add(-confirmGap), Outcome: "ok"}}
			case "future":
				last.At = now.Add(time.Second)
			}
			d.Quality[id] = append(d.Quality[id], last)
			jobs := s.reserve(p, now, cs)
			if len(jobs) != 1 || jobs[0].host != gitHost || s.Charged != maxTransfer || s.ChargedByHost[rawHost] != 0 {
				t.Fatal("ineligible confirmation blocked another host")
			}
		})
	}
}

func TestConcurrentFirstHoldsAndInterruptedRetry(t *testing.T) {
	for _, slots := range []int64{1, 2, 3, 4} {
		p, s, now, cs := confirmationCase(t)
		p.Concurrency = 2
		p.DailyBytes = slots * maxTransfer
		s.Hosts[gitHost].LastDemand = now
		jobs := s.reserve(p, now, cs)
		if len(jobs) != int(slots/2) {
			t.Fatal("overbooked first measurements", slots, len(jobs))
		}
		for _, j := range jobs {
			s.record(j, Result{At: now, Outcome: "ok", Bytes: maxTransfer})
		}
		at := now.Add(confirmGap)
		confirmed := s.reserve(p, at, cs)
		if len(confirmed) != len(jobs) || s.Charged > p.DailyBytes {
			t.Fatal("concurrent protection failed", slots, len(confirmed))
		}
		// Simulate a lost reply. Prepayment stays charged even if the first
		// success is still fresh enough to try again.
		if slots == 3 {
			at = at.Add(time.Minute)
			retry := s.reserve(p, at, cs)
			if len(retry) != 1 || retry[0].host != jobs[0].host || retry[0].exploration != jobs[0].exploration || s.Charged != p.DailyBytes {
				t.Fatal("lost cost or duplicate assignment")
			}
		}
	}
}

func TestCommitmentsSurviveTrialContention(t *testing.T) {
	p, s, now, cs := confirmationCase(t)
	p.ValidatePredictions = true
	g, d := s.Hosts[gitHost], s.Hosts[rawHost]
	trialReady(g, now)
	d.Quality["out"] = []Result{{At: now.Add(-time.Minute), Outcome: "ok"}}
	p.DailyBytes = 2 * maxTransfer
	if jobs := s.reserve(p, now, cs); len(jobs) > 0 || g.Trial != nil {
		t.Fatal("validation stole confirmation credit")
	}
	p.DailyBytes = 3 * maxTransfer
	first := s.reserve(p, now, cs)[0]
	if g.Trial == nil || first.host != gitHost {
		t.Fatal("no trial")
	}
	s.record(first, Result{At: now, Outcome: "ok", Bytes: maxTransfer})
	d.Quality["out"][0].At = now.Add(-860 * time.Second)
	second, log := s.reserveBatch(p, now.Add(30*time.Second), cs)
	if len(second) != 1 || second[0].host != gitHost || !g.Trial.Second || !log[rawHost].Urgent || log[gitHost].Action != "validation_second" {
		t.Fatal("pending second trial displaced")
	}
}

func TestDecisionJournalAndNoSyntheticDemand(t *testing.T) {
	p, s, now, cs := confirmationCase(t)
	now = time.Now().UTC()
	dir := t.TempDir()
	s.prepare(p, now)
	s.Day = now.Format(time.DateOnly)
	s.Hosts[rawHost].LastDemand = now
	if err := s.save(dir); err != nil {
		t.Fatal(err)
	}
	reads := 0
	w := Worker{Dir: dir, Policy: p, Inventory: func(context.Context) ([]Candidate, error) { reads++; return cs, nil }}
	w.runBatch = func(context.Context, string, string, []job) ([]Result, error) {
		t.Fatal("unexpected I/O")
		return nil, nil
	}
	active := map[string]time.Time{}
	if err := w.cycle(t.Context(), nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := w.cycle(t.Context(), nil, active); err != nil || reads != 0 {
		t.Fatal("prior session enabled probes", err)
	}
	s.Hosts[rawHost].LastDemand = time.Time{}
	if err := s.save(dir); err != nil {
		t.Fatal(err)
	}
	old := now.Add(-8 * time.Minute)
	if err := w.cycle(t.Context(), []Demand{{Host: rawHost, At: old, Start: old.Add(-time.Second), ID: "real"}}, active); err != nil {
		t.Fatal(err)
	}
	files, _ := filepath.Glob(filepath.Join(dir, "history", "*.jsonl"))
	var found bool
	for _, file := range files {
		b, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
			var e Entry
			if err := json.Unmarshal([]byte(line), &e); err != nil {
				t.Fatal(err)
			}
			if e.Scheduling != nil {
				if e.Event != "ranking" || e.Host != rawHost || e.Scheduling.Action != "wait_window" || e.Scheduling.DemandLeftMS > 120000 {
					t.Fatalf("bad decision: %+v", e.Scheduling)
				}
				found = true
			}
		}
	}
	if !found || reads != 1 {
		t.Fatal("missing scheduling evidence")
	}
}

func TestDoNotCommitLastOpportunityToAnotherTrial(t *testing.T) {
	p, s, now, cs := confirmationCase(t)
	p.ValidatePredictions = true
	trialReady(s.Hosts[gitHost], now)
	d := s.Hosts[rawHost]
	d.LastDemand = now.Add(-demandTTL + 45*time.Second)
	d.Quality["out"] = []Result{{At: now.Add(-190 * time.Second), Outcome: "ok"}}
	j, log := s.reserveBatch(p, now, cs)
	if len(j) != 1 || j[0].host != gitHost || log[gitHost].Action != "first" || s.Hosts[gitHost].Trial != nil {
		t.Fatal("committed a trial that would displace the last confirmation")
	}
	s.record(j[0], Result{At: now, Outcome: "ok", Bytes: 5000})
	j, log = s.reserveBatch(p, now.Add(35*time.Second), cs)
	if len(j) != 1 || j[0].host != rawHost || log[rawHost].Action != "confirm" || !log[rawHost].Urgent {
		t.Fatal("missed the last Raw opportunity")
	}
}

func TestConfirmationAccountingAcrossTranchesAndRollover(t *testing.T) {
	for _, parallel := range []int{1, 2} {
		p, s, _, _ := confirmationCase(t)
		p.ValidatePredictions = true
		p.Concurrency = parallel
		p.HostDailyBytes = map[string]int64{rawHost: 2621440}
		now := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
		cs := make([]Candidate, 100)
		for i := range cs {
			cs[i] = Candidate{ID: string(rune(0x1000 + i)), Main: i%2 == 0}
		}
		s.Day = ""
		var raw, git, scores int
		var tranche [6]int
		for end := now.Add(24*time.Hour + 10*time.Minute); now.Before(end); now = now.Add(35 * time.Second) {
			s.prepare(p, now)
			for _, d := range s.Hosts {
				d.LastDemand = now
			}
			jobs, log := s.reserveBatch(p, now, cs)
			if len(jobs) == 0 || len(jobs) > parallel {
				t.Fatalf("bad batch at %v", now)
			}
			if s.Charged > p.DailyBytes || s.ChargedByHost[rawHost] > p.HostDailyBytes[rawHost]*int64(now.Hour()/4+1)/6 {
				t.Fatal("over release or daily budget")
			}
			for _, j := range jobs {
				bytes := int64(6000)
				if j.host == rawHost {
					tranche[now.Hour()/4]++
					raw++
					if log[rawHost].Action == "confirm" {
						scores++
					}
					bytes = 27000
				} else {
					git++
				}
				s.record(j, Result{At: now.Add(2 * time.Second), Outcome: "ok", Bytes: bytes})
			}
			if s.ChargedByHost[rawHost]+s.ChargedByHost[gitHost] != s.Charged {
				t.Fatal("incorrect ledger after refunds")
			}
		}
		for _, n := range tranche {
			if n == 0 {
				t.Fatal("release starvation", tranche)
			}
		}
		if raw == 0 || git <= raw || scores < 1 {
			t.Fatal("starvation", raw, git, scores)
		}
	}
}

func TestCompetingDeadlinesIgnorePolicyOrder(t *testing.T) {
	for _, reverse := range []bool{false, true} {
		for _, tc := range []struct {
			rawLeft, gitLeft int
			want             string
		}{
			{12, 30, rawHost}, {25, 10, gitHost}, {40, 10, gitHost},
			{10, 40, rawHost}, {35, 35, gitHost}, {55, 55, gitHost},
		} {
			p, s, now, cs := confirmationCase(t)
			if reverse {
				p.Hosts[0], p.Hosts[1] = p.Hosts[1], p.Hosts[0]
			}
			for h, d := range s.Hosts {
				left := tc.gitLeft
				if h == rawHost {
					left = tc.rawLeft
					d.LastAttempt = now.Add(-time.Minute)
				}
				d.LastDemand = now.Add(-demandTTL + time.Duration(left)*time.Second)
				d.Quality["in"] = []Result{{Outcome: "ok", At: now.Add(-confirmGap)}}
			}
			jobs, decisions := s.reserveBatch(p, now, cs)
			if len(jobs) != 1 || jobs[0].host != tc.want || decisions[tc.want].Action != "confirm" {
				t.Fatalf("deadline or fair tie-break lost: order=%v case=%+v", p.Hosts, tc)
			}
		}
	}
}

func TestConfirmationWaitsForInventoryAndRetainsCrossHostArm(t *testing.T) {
	p, s, now, cs := confirmationCase(t)
	p.CrossHostExperiment = true
	d := s.Hosts[rawHost]
	s.Hosts[gitHost].Quality["in"] = []Result{{At: now, Outcome: "ok"}}
	jobs, decisions := s.reserveBatch(p, now, nil)
	if len(jobs) != 0 || decisions[rawHost].Action != "wait_candidate" || d.Attempts != 0 || len(d.OpenBlocks) != 0 {
		t.Fatal("empty inventory consumed an allocation")
	}
	first := s.reserve(p, now, cs)[0]
	if x := first.exploration; x == nil || x.BlockStart == nil || x.Arm == "independent" {
		t.Fatal("lost experimental arm")
	}
	s.record(first, Result{At: now, Outcome: "ok", Bytes: 21000})
	next := s.reserve(p, now.Add(confirmGap), cs)[0]
	if next.exit.ID != first.exit.ID || first.exploration != next.exploration || len(d.OpenBlocks) != 1 {
		t.Fatal("confirmation changed the cross-host assignment")
	}
}

func TestRawTrialSecondPrecedesUrgentGit(t *testing.T) {
	p, s, now, cs := confirmationCase(t)
	p.ValidatePredictions = true
	raw, git := s.Hosts[rawHost], s.Hosts[gitHost]
	trialReady(raw, now)
	first := s.reserve(p, now, cs)[0]
	s.record(first, Result{At: now, Outcome: "ok", Bytes: 21000})
	git.LastDemand = now.Add(-demandTTL + 50*time.Second)
	git.Quality["in"] = []Result{{At: now.Add(-confirmGap), Outcome: "ok"}}
	second, log := s.reserveBatch(p, now.Add(30*time.Second), cs)
	if len(second) != 1 || !log[gitHost].Urgent || log[rawHost].Action != "validation_second" || second[0].host != rawHost {
		t.Fatal("committed Raw validation was displaced")
	}
}
