package shadowtraffic

import (
	"cmp"
	"slices"
	"time"
)

// Scheduling describes one host's opportunity at reservation time. It is
// written alongside the inventory snapshot, never charged to either ledger.
type Scheduling struct {
	At           time.Time `json:"as_of"`
	Action       string    `json:"action"`
	DemandLeftMS int64     `json:"demand_left_ms"`
	Pending      int       `json:"pending"`
	Ready        int       `json:"ready"`
	Urgent       bool      `json:"urgent"`
}

type confirmationPlan struct {
	decision    *Scheduling
	next        *Candidate
	deadline    time.Time
	protectNext bool
}

func (d *Destination) confirmations(cs []Candidate, now time.Time, interval time.Duration) confirmationPlan {
	end := d.LastDemand.Add(demandTTL)
	log := &Scheduling{At: now, Action: "wait_turn", DemandLeftMS: end.Sub(now).Milliseconds()}
	plan := confirmationPlan{decision: log}
	// Each successful, unpaired first probe can fund exactly one confirmation.
	// Reconstruct from the current inventory on every pass, including after a
	// restart. A previously scored pair can still renew, but gets no hold.
	var deadlines []time.Time
	var oldest time.Time
	for i, c := range cs {
		q := d.Quality[c.ID]
		if len(q) == 0 || now.Before(d.Cooldown[c.ID]) {
			continue
		}
		last := q[len(q)-1]
		if last.Outcome != "ok" || last.At.After(now) || now.Sub(last.At) >= freshness {
			continue
		}
		if len(q) == 2 && q[0].Outcome == "ok" && last.At.Sub(q[0].At) < freshness {
			continue
		}
		limit := last.At.Add(freshness)
		if end.Before(limit) {
			limit = end
		}
		ready := last.At.Add(confirmGap)
		if !ready.Before(limit) {
			continue
		}
		log.Pending++
		// Starting a validation now would also commit the next batch.
		// This matters even if the 200 s gap has not quite elapsed.
		if !now.Add(2 * (interval + pollInterval)).Before(limit) {
			plan.protectNext = true
		}
		if now.Before(ready) {
			continue
		}
		deadlines = append(deadlines, limit)
		if plan.next == nil || last.At.Before(oldest) {
			plan.next, plan.deadline, oldest = &cs[i], limit, last.At
		}
	}
	// If skipping one batch could forfeit any ready confirmation, beat the
	// normal host rotation. Multiple exits can share a demand deadline.
	log.Ready = len(deadlines)
	slices.SortFunc(deadlines, time.Time.Compare)
	for i, limit := range deadlines {
		if !now.Add(time.Duration(i+1) * (interval + pollInterval)).Before(limit) {
			log.Urgent = true
			break
		}
	}
	return plan
}

// Only tie-breaking changes when the experiment is enabled. A committed
// second validation request retains its priority over every exploration.
func (s *State) orderHosts(hosts []string, plans map[string]confirmationPlan, p Policy, now time.Time) {
	interval := time.Duration(p.IntervalSeconds) * time.Second
	slices.SortFunc(hosts, func(a, b string) int {
		if p.ValidatePredictions {
			x, y := s.Hosts[a].Trial.pending(now, interval), s.Hosts[b].Trial.pending(now, interval)
			if x != y {
				if x {
					return -1
				}
				return 1
			}
		}
		if plans != nil {
			left, right := plans[a], plans[b]
			if left.decision.Urgent != right.decision.Urgent {
				if left.decision.Urgent {
					return -1
				}
				return 1
			}
			if left.decision.Urgent && !left.deadline.Equal(right.deadline) {
				return left.deadline.Compare(right.deadline)
			}
		}
		return cmp.Or(s.Hosts[a].LastAttempt.Compare(s.Hosts[b].LastAttempt), cmp.Compare(a, b))
	})
}

// firstSlot admits a new pair only if the next probe could still be started
// within known demand. The gap starts at completion, so allow a probe timeout
// and one polling tick. Future demand and network delays are unknown.
func (d *Destination) firstSlot(now time.Time, interval time.Duration) bool {
	return now.Add(max(confirmGap+probeTimeout, interval) + pollInterval).Before(d.LastDemand.Add(demandTTL))
}
