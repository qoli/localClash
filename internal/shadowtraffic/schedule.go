package shadowtraffic

import (
	"cmp"
	"math/rand/v2"
	"slices"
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
	host string
	exit Candidate
}

func (d *Destination) next(candidates []Candidate, now time.Time) *Candidate {
	// Confirm due measurements before starting new pairs. Alternate pools and
	// periodically revisit expired evidence even with a large unseen inventory.
	var best *Candidate
	bestPriority := 100
	var oldest time.Time
	for i, c := range candidates {
		if now.Before(d.Cooldown[c.ID]) {
			continue
		}
		q := d.Quality[c.ID]
		priority := 4
		var last time.Time
		if len(q) > 0 {
			r := q[len(q)-1]
			last = r.At
			age := now.Sub(last)
			if age < confirmGap {
				continue
			}
			if age < freshness {
				if r.Outcome != "ok" || len(q) == 2 && q[0].Outcome == "ok" && now.Sub(q[0].At) < freshness {
					continue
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
		if priority < bestPriority || priority == bestPriority && last.Before(oldest) {
			best = &candidates[i]
			bestPriority = priority
			oldest = last
		}
	}
	return best
}

func (d *Destination) rank(candidates []Candidate, now time.Time) {
	r := Ranking{At: now}
	for _, c := range candidates {
		if now.Before(d.Cooldown[c.ID]) {
			continue
		}
		q := d.Quality[c.ID]
		if len(q) != 2 || q[0].Outcome != "ok" || q[1].Outcome != "ok" || q[1].At.Sub(q[0].At) < confirmGap || q[1].At.After(now) || now.Sub(q[0].At) >= freshness {
			continue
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
}

func (s *State) due(p Policy, now time.Time) []string {
	if !p.Enabled || s.Day != now.UTC().Format(time.DateOnly) || s.Charged > p.DailyBytes-maxTransfer || now.Sub(s.LastBatch) < time.Duration(p.IntervalSeconds)*time.Second {
		return nil
	}
	var hosts []string
	for _, h := range p.Hosts {
		d := s.Hosts[h]
		if d != nil && !d.LastDemand.After(now) && now.Sub(d.LastDemand) < demandTTL && !now.Before(d.PausedUntil) {
			hosts = append(hosts, h)
		}
	}
	slices.SortFunc(hosts, func(a, b string) int {
		return cmp.Or(s.Hosts[a].LastAttempt.Compare(s.Hosts[b].LastAttempt), cmp.Compare(a, b))
	})
	return hosts
}

func (s *State) reserve(p Policy, now time.Time, candidates []Candidate) []job {
	var jobs []job
	for _, h := range s.due(p, now) {
		if len(jobs) >= p.Concurrency || s.Charged > p.DailyBytes-maxTransfer {
			break
		}
		d := s.Hosts[h]
		var c *Candidate
		if p.ValidatePredictions && (s.Charged <= p.DailyBytes-2*maxTransfer || d.Trial != nil) {
			c = d.validation(candidates, now, time.Duration(p.IntervalSeconds)*time.Second)
		} else {
			d.Trial = nil
		}
		if c == nil {
			c = d.next(candidates, now)
		}
		if c == nil {
			continue
		}
		d.LastAttempt = now
		d.Attempts++
		jobs = append(jobs, job{h, *c})
		// Persist the worst case before network I/O. A crash cannot grant credit.
		s.Charged += maxTransfer
		s.LastBatch = now
	}
	return jobs
}

func (s *State) record(j job, r Result) {
	d := s.Hosts[j.host]
	s.Charged -= maxTransfer - r.Bytes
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
