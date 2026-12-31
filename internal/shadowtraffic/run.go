package shadowtraffic

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	"localclash/internal/logarchive"
	"localclash/internal/mihomoapi"
	"localclash/internal/poolcontract"
	"localclash/internal/runtimesupervision"
)

func load(dir string) (*State, error) {
	b, err := os.ReadFile(filepath.Join(dir, "state.json"))
	if err != nil {
		return nil, err
	}
	var s State
	if json.Unmarshal(b, &s) != nil || s.Version != schema || s.Hosts == nil || s.Charged < 0 || s.Charged > 1<<30 {
		return nil, errors.New("invalid shadow state")
	}
	if _, err := time.Parse(time.DateOnly, s.Day); err != nil {
		return nil, errors.New("invalid shadow budget day")
	}
	remaining := s.Charged
	for h, used := range s.ChargedByHost {
		if profiles[h].name == "" || used < 0 || used > remaining {
			return nil, errors.New("invalid shadow host accounting")
		}
		remaining -= used
	}
	for h, d := range s.Hosts {
		if d == nil || d.Quality == nil || profiles[h].name == "" {
			return nil, errors.New("invalid shadow destination")
		}
	}
	return &s, nil
}

func (s *State) save(dir string) error {
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	return poolcontract.WriteFile(filepath.Join(dir, "state.json"), b)
}

func Report(dir string, now time.Time) (*State, error) {
	s, err := load(dir)
	if err != nil {
		return nil, err
	}
	var p Policy
	for h, d := range s.Hosts {
		p.Hosts = append(p.Hosts, h)
		d.Ranking = d.Ranking.valid(now)
		d.Previous = nil
	}
	s.prepare(p, now)
	for _, d := range s.Hosts {
		d.Summary = &Summary{}
		for _, c := range d.Comparisons {
			d.Summary.Main.add(c.Actual, c.Ranking.Main)
			d.Summary.Across.add(c.Actual, c.Ranking.Across)
		}
	}
	return s, nil
}

type Worker struct {
	Dir, Core string
	Policy    Policy
	Check     func() error
	Inventory func(context.Context) ([]Candidate, error)
	runBatch  func(context.Context, string, string, []job) ([]Result, error)
}

// The lock is private to this worker directory. Neither Smart nor the
// production pool publisher waits for it.
func (w Worker) cycle(ctx context.Context, pending []Demand, active map[string]time.Time) error {
	return runtimesupervision.WithLock(w.Dir, func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		s, err := load(w.Dir)
		if errors.Is(err, os.ErrNotExist) {
			s = &State{Version: schema, Hosts: map[string]*Destination{}}
		} else if err != nil {
			return err
		}
		now := time.Now().UTC()
		if s.Day != now.Format(time.DateOnly) || active == nil {
			if err := prune(w.Dir, now); err != nil {
				return err
			}
		}
		s.prepare(w.Policy, now)
		if active == nil {
			for _, d := range s.Hosts {
				d.Trial = nil
				d.Previous = nil
				d.Ranking = Ranking{}
			}
		}
		dirty := active == nil // initialize a readable idle report before subscribing
		for _, v := range pending {
			if d := s.Hosts[v.Host]; d != nil && now.Sub(v.At) < demandTTL && d.observe(v) {
				last := d.Comparisons[len(d.Comparisons)-1]
				if err := appendHistory(w.Dir, Entry{Event: "comparison", Host: v.Host, Profile: d.Profile, Comparison: &last}); err != nil {
					return err
				}
				dirty = true
				active[v.Host] = d.LastDemand
			}
		}
		// A restart must see new demand before spending any more budget.
		p := w.Policy
		p.Hosts = nil
		for _, h := range w.Policy.Hosts {
			if now.Sub(active[h]) < demandTTL {
				p.Hosts = append(p.Hosts, h)
			}
		}
		if len(s.due(p, now)) == 0 {
			if dirty {
				return s.save(w.Dir)
			}
			return nil
		}
		readCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		candidates, err := w.Inventory(readCtx)
		if err != nil {
			return err
		}
		if err := readCtx.Err(); err != nil {
			return err
		}
		now = time.Now().UTC()
		jobs, decisions := s.reserveBatch(p, now, candidates)
		s.LastBatch = now // throttle inventory reads even when nothing is eligible
		if err := s.save(w.Dir); err != nil {
			return err
		}
		entry := func(j job, kind string, r *Result) error {
			d := s.Hosts[j.host]
			return appendHistory(w.Dir, Entry{Event: kind, Host: j.host, Profile: d.Profile, Attempt: d.Attempts, Endpoint: j.exit.ID, Trial: d.Trial, Exploration: j.exploration, Result: r})
		}
		if len(jobs) > 0 {
			for _, j := range jobs {
				if err := entry(j, "reserved", nil); err != nil {
					return err
				}
			}
			results, err := w.runBatch(ctx, w.Core, w.Dir, jobs)
			if err != nil {
				for _, j := range jobs {
					if e := entry(j, "interrupted", nil); e != nil {
						return e
					}
				}
				return err
			}
			for i, j := range jobs {
				results[i].Main = j.exit.Main
				if err := entry(j, "probe", &results[i]); err != nil {
					return err
				}
				s.record(j, results[i])
			}
		}
		now = time.Now().UTC()
		for h, d := range s.Hosts {
			coverage := d.rank(candidates, now)
			coverage.Active = !active[h].After(now) && now.Sub(active[h]) < demandTTL
			if err := appendHistory(w.Dir, Entry{Event: "ranking", At: now, Host: h, Profile: d.Profile, Ranking: &d.Ranking, Coverage: &coverage, Scheduling: decisions[h]}); err != nil {
				return err
			}
		}
		return s.save(w.Dir)
	})
}

func (w Worker) Run(parent context.Context, client *mihomoapi.Client) error {
	if !w.Policy.Enabled {
		return errors.New("shadow exploration is disabled")
	}
	if err := os.MkdirAll(w.Dir, 0700); err != nil {
		return err
	}
	if err := w.cycle(parent, nil, nil); err != nil {
		return err
	}
	if w.runBatch == nil {
		w.runBatch = execute
	}
	ctx, cancel := context.WithCancelCause(parent)
	defer cancel(nil)
	events := make(chan Demand, 256)
	pulse := make(chan struct{}, 1)
	lastFrame := time.Now()
	connected := false
	lastHeartbeat := lastFrame
	done := make(chan struct{})
	defer func() { cancel(nil); <-done }()
	go func() {
		defer close(done)
		err := logarchive.WatchTraffic(ctx, client, func(r logarchive.Record) {
			if v, ok := w.Policy.Parse(r.Message, r.ReceivedAt); ok {
				select {
				case events <- v:
				case <-ctx.Done():
				}
			}
		}, func() {
			select {
			case pulse <- struct{}{}:
			default:
			}
		})
		cancel(err)
	}()
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	active := map[string]time.Time{}
	var pending []Demand
	for {
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-pulse:
			lastFrame = time.Now()
			if !connected {
				if err := StreamEvent(w.Dir, "connected"); err != nil {
					return err
				}
				connected = true
			}
		case v := <-events:
			pending = append(pending, v)
			if len(pending) == 256 {
				if err := w.cycle(ctx, pending, active); err != nil {
					return err
				}
				pending = pending[:0]
			}
		case now := <-ticker.C:
			if now.Sub(lastFrame) > 90*time.Second {
				return errors.New("shadow controller stream idle")
			}
			if w.Check != nil {
				if err := w.Check(); err != nil {
					return err
				}
			}
			if connected && now.Sub(lastHeartbeat) >= time.Minute {
				if err := StreamEvent(w.Dir, "heartbeat"); err != nil {
					return err
				}
				lastHeartbeat = now
			}
			for h, at := range active {
				if now.Sub(at) >= demandTTL {
					delete(active, h)
				}
			}
			if len(pending) == 0 && len(active) == 0 {
				continue
			}
			if err := w.cycle(ctx, pending, active); err != nil {
				return err
			}
			pending = pending[:0]
		}
	}
}
