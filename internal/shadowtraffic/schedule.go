package shadowtraffic

import (
	"math/rand/v2"
	"strings"
	"time"

	"localclash/internal/poolcontract"
	"localclash/internal/poolprepare"
	"localclash/internal/smartexternal"
)

type Candidate struct {
	ID         string
	Main       bool
	Definition map[string]any
}

// Candidates uses the live controller's endpoint identities. Display names
// only join this generation's subscription definitions to that snapshot.
func Candidates(input poolcontract.Input, sample poolprepare.AutomaticSample, blocked map[string]bool) []Candidate {
	if input.Revision != sample.Revision || sample.Validate() != nil {
		return nil
	}
	definitions := map[string]map[string]any{}
	for _, def := range input.Proxies {
		name, _ := def["name"].(string)
		definitions[poolprepare.AutomaticNameKey(name)] = def
	}
	members := map[string]bool{}
	for _, id := range sample.Members {
		members[id] = true
	}
	aliases := map[int]bool{}
	seen := map[string]bool{}
	var out []Candidate
	// Process members first so an alias never re-enters as an outside exit.
	for _, main := range []bool{true, false} {
		for _, x := range sample.Proxies {
			if members[x.Key] != main || aliases[x.Alias] || seen[x.Endpoint] || blocked[x.Endpoint] || !smartexternal.ValidEndpointID(x.Endpoint) {
				continue
			}
			def := definitions[x.Key]
			kind, _ := def["type"].(string)
			switch strings.ToLower(kind) {
			case "ss", "ssr", "vmess", "vless", "trojan", "hysteria", "hysteria2", "tuic", "anytls", "socks5", "http", "snell":
			default:
				continue
			}
			if def["dialer-proxy"] != nil || (!main && !x.Health.Alive) {
				continue
			}
			aliases[x.Alias] = true
			seen[x.Endpoint] = true
			out = append(out, Candidate{x.Endpoint, main, def})
		}
	}
	rand.Shuffle(len(out), func(i, j int) { out[i], out[j] = out[j], out[i] })
	return out
}

type job struct {
	host        string
	exit        Candidate
	exploration *Exploration
}

// A negative priority excludes an exit. Priorities 0 and 1 are confirmations.
func (d *Destination) priority(c Candidate, now time.Time) (int, time.Time) {
	if now.Before(d.Cooldown[c.ID]) {
		return -1, time.Time{}
	}
	q := d.Quality[c.ID]
	priority := 4
	var last time.Time
	if len(q) > 0 {
		r := q[len(q)-1]
		last = r.At
		age := now.Sub(last)
		if age < confirmGap {
			return -1, time.Time{}
		}
		if age < freshness {
			if r.Outcome != "ok" || len(q) == 2 && q[0].Outcome == "ok" && now.Sub(q[0].At) < freshness {
				return -1, time.Time{}
			}
			priority = 0
		} else if d.Attempts%5 == 4 {
			priority = 2
		} else {
			priority = 6
		}
	}
	// Prefer an alternative to the most recent observed exit within each pool.
	if priority != 0 && len(d.Comparisons) > 0 && c.ID == d.Comparisons[len(d.Comparisons)-1].Actual {
		priority++
	}
	if c.Main != (d.Attempts%2 == 0) {
		priority++
	}
	return priority, last
}

func (d *Destination) next(candidates []Candidate, now time.Time) *Candidate {
	// Confirm due measurements before starting new pairs. Alternate pools and
	// periodically revisit expired evidence even with a large unseen inventory.
	var best *Candidate
	bestPriority := 100
	var oldest time.Time
	for i, c := range candidates {
		priority, last := d.priority(c, now)
		if priority < 0 {
			continue
		}
		if priority < bestPriority || priority == bestPriority && last.Before(oldest) {
			best = &candidates[i]
			bestPriority = priority
			oldest = last
		}
	}
	return best
}

func (d *Destination) rank(candidates []Candidate, now time.Time) Coverage {
	coverage := Coverage{Eligible: len(candidates), ByArm: make(map[string]int)}
	r := Ranking{At: now}
	for _, c := range candidates {
		if c.Main {
			coverage.MainEligible++
		}
		if now.Before(d.Cooldown[c.ID]) {
			continue
		}
		q := d.Quality[c.ID]
		if len(q) != 2 || q[0].Outcome != "ok" || q[1].Outcome != "ok" || q[1].At.Sub(q[0].At) < confirmGap || q[1].At.After(now) || now.Sub(q[0].At) >= freshness {
			continue
		}
		coverage.Scored++
		if c.Main {
			coverage.MainScored++
		}
		if x := q[0].Exploration; x != nil {
			coverage.ByArm[x.Arm]++
		}
		choice := &Choice{c.ID, c.Main, (q[0].ElapsedMS + q[1].ElapsedMS) / 2, q[0].At.Add(freshness)}
		better := func(x *Choice) bool {
			return x == nil || choice.MeanMS < x.MeanMS || choice.MeanMS == x.MeanMS && choice.Endpoint < x.Endpoint
		}
		if c.Main && better(r.Main) {
			r.Main = choice
		}
		if better(r.Across) {
			r.Across = choice
		}
	}
	if !d.Ranking.At.IsZero() {
		d.Previous = append(d.Previous, d.Ranking)
		if len(d.Previous) > 64 {
			d.Previous = d.Previous[1:]
		}
	}
	d.Ranking = r
	return coverage
}

func (s *State) due(p Policy, now time.Time) []string {
	if !p.Enabled || s.Day != now.UTC().Format(time.DateOnly) || s.Charged > p.DailyBytes-maxTransfer || now.Sub(s.LastBatch) < time.Duration(p.IntervalSeconds)*time.Second {
		return nil
	}
	var hosts []string
	for _, h := range p.Hosts {
		d := s.Hosts[h]
		if d != nil && !d.LastDemand.After(now) && now.Sub(d.LastDemand) < demandTTL && !now.Before(d.PausedUntil) && s.allowance(p, h, now) >= maxTransfer {
			hosts = append(hosts, h)
		}
	}
	return hosts
}

func (s *State) reserveBatch(p Policy, now time.Time, candidates []Candidate) ([]job, map[string]*Scheduling) {
	hosts := s.due(p, now)
	interval := time.Duration(p.IntervalSeconds) * time.Second
	var jobs []job
	var plans map[string]confirmationPlan
	var decisions map[string]*Scheduling
	var held int64
	var protectNext bool
	if p.PrioritizeConfirmations {
		plans = make(map[string]confirmationPlan, len(hosts))
		decisions = make(map[string]*Scheduling, len(hosts))
		for _, h := range hosts {
			plan := s.Hosts[h].confirmations(candidates, now, interval)
			plans[h], decisions[h] = plan, plan.decision
			held += int64(plan.decision.Pending) * maxTransfer
			protectNext = protectNext || plan.protectNext
		}
	}
	s.orderHosts(hosts, plans, p, now)
	for _, h := range hosts {
		if len(jobs) >= p.Concurrency || p.DailyBytes-s.Charged < maxTransfer {
			break
		}
		d := s.Hosts[h]
		plan := plans[h]
		log := plan.decision
		// Holds overlap the host and global limits. Subtract each from its
		// own balance before taking the minimum, never from the other host.
		credit := s.allowance(p, h, now)
		if log != nil {
			credit -= int64(log.Pending) * maxTransfer
		}
		free := min(credit, p.DailyBytes-s.Charged-held)
		end := d.LastDemand.Add(demandTTL)
		var c *Candidate
		canValidate := free >= 2*maxTransfer && plan.next == nil &&
			!plan.protectNext && !(p.Concurrency == 1 && protectNext) &&
			(log == nil || now.Add(interval+pollInterval).Before(end))
		if p.ValidatePredictions && (d.Trial != nil || canValidate) {
			c = d.validation(candidates, now, interval)
		} else {
			d.Trial = nil
		}
		var x *Exploration
		switch {
		case c != nil:
			if !d.Trial.Second {
				held += maxTransfer
			}
			if log != nil {
				log.Action = "validation_first"
				if d.Trial.Second {
					log.Action = "validation_second"
				}
			}
		case plan.next != nil:
			c = plan.next
			held -= maxTransfer // replace this hold with the actual prepayment below
			log.Action = "confirm"
			q := d.Quality[c.ID]
			x = q[len(q)-1].Exploration
		default:
			c = d.next(candidates, now)
			if c == nil {
				if log != nil {
					log.Action = "wait_candidate"
				}
				continue
			}
			priority, _ := d.priority(*c, now)
			if log != nil {
				log.Action = "refresh"
				needed := int64(maxTransfer)
				if priority >= 2 {
					if !d.firstSlot(now, interval) {
						log.Action = "wait_window"
						continue
					}
					needed *= 2
					log.Action = "first"
				}
				if free < needed {
					log.Action = "wait_budget"
					continue
				}
				if priority >= 2 {
					held += maxTransfer // protect a possible success from this batch
				}
			} else if free < maxTransfer {
				continue
			}
			if p.CrossHostExperiment && h == rawHost {
				c, x = d.explore(candidates, c, s.Hosts[gitHost], now, rand.IntN(2) == 1)
			} else if log != nil && priority >= 2 {
				x = &Exploration{FirstAttempt: d.Attempts + 1, Started: now, Main: c.Main, Arm: "independent"}
			}
		}
		d.LastAttempt = now
		d.Attempts++
		jobs = append(jobs, job{host: h, exit: *c, exploration: x})
		// Persist the worst case before network I/O. A crash cannot grant credit.
		s.Charged += maxTransfer
		s.ChargedByHost[h] += maxTransfer
		s.LastBatch = now
	}
	return jobs, decisions
}

func (s *State) record(j job, r Result) {
	d := s.Hosts[j.host]
	s.Charged -= maxTransfer - r.Bytes
	s.ChargedByHost[j.host] -= maxTransfer - r.Bytes
	// Only the first measurement can seed an experimental pair. When the
	// first success expires, renewing the second success is maintenance, not
	// another conversion (or charge) for the original assignment.
	if j.exploration != nil && j.exploration.FirstAttempt == d.Attempts {
		r.Exploration = j.exploration
	}
	r.Main = j.exit.Main
	if t := d.Trial; t != nil {
		if t.Second || r.Status == 429 {
			d.Trial = nil
		}
		if r.Outcome != "ok" {
			if d.Cooldown == nil {
				d.Cooldown = map[string]time.Time{}
			}
			d.Cooldown[j.exit.ID] = r.At.Add(freshness)
		}
	} else {
		q := append(d.Quality[j.exit.ID], r)
		d.Quality[j.exit.ID] = q[max(0, len(q)-2):]
	}
	if r.Status == 429 {
		d.PausedUntil = r.At.Add(time.Hour)
	}
}
