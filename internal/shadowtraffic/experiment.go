package shadowtraffic

import (
	"math/rand/v2"
	"time"
)

// Exploration freezes the admission decision before I/O. A confirmation
// inherits its first probe's assignment, even if Git evidence has since aged.
type Exploration struct {
	FirstAttempt int        `json:"first_attempt"`
	Started      time.Time  `json:"started_at"`
	BlockStart   *time.Time `json:"block_started_at,omitempty"`
	Main         bool       `json:"in_main"`
	Arm          string     `json:"arm"`
	Eligible     int        `json:"eligible"`
	WithGit      int        `json:"with_git_success"`
	GitAt        *time.Time `json:"git_success_at,omitempty"`
}

// Randomize the first arm in each two-opportunity block. Only the order is
// fixed. The next slot must still have demand, budget and a fresh contrast.
type AllocationBlock struct {
	Started     time.Time `json:"started_at"`
	GuidedFirst bool      `json:"guided_first"`
}

func (d *Destination) assign(x *Exploration, guidedFirst bool) {
	pool := "outside"
	if x.Main {
		pool = "main"
	}
	if d.OpenBlocks == nil {
		d.OpenBlocks = make(map[string]AllocationBlock)
	}
	guided := guidedFirst
	if prev, ok := d.OpenBlocks[pool]; ok {
		x.BlockStart = &prev.Started
		guided = !prev.GuidedFirst
		delete(d.OpenBlocks, pool)
	} else {
		x.BlockStart = &x.Started
		d.OpenBlocks[pool] = AllocationBlock{x.Started, guidedFirst}
	}
	x.Arm = "control"
	if guided {
		x.Arm = "guided"
	}
}

// Coverage is an inventory snapshot, never an input to Smart.
type Coverage struct {
	Active       bool           `json:"active"`
	Eligible     int            `json:"eligible"`
	Scored       int            `json:"scored"`
	MainEligible int            `json:"main_eligible"`
	MainScored   int            `json:"main_scored"`
	ByArm        map[string]int `json:"scored_by_arm,omitempty"`
}

func (d *Destination) recentSuccess(id string, now time.Time) (time.Time, bool) {
	if d == nil || now.Before(d.PausedUntil) || now.Before(d.Cooldown[id]) {
		return time.Time{}, false
	}
	q := d.Quality[id]
	if len(q) == 0 {
		return time.Time{}, false
	}
	r := q[len(q)-1]
	return r.At, r.Outcome == "ok" && !r.At.After(now) && now.Sub(r.At) < freshness
}

// Randomize only when a real contrast exists. Both arms have the same
// destination, pool, eligibility and urgency. A control can also draw a Git
// success by chance. Never influence a confirmation or a held-out trial.
func (d *Destination) explore(cs []Candidate, base *Candidate, git *Destination, now time.Time, guidedFirst bool) (*Candidate, *Exploration) {
	priority, _ := d.priority(*base, now)
	if priority < 2 {
		q := d.Quality[base.ID]
		return base, q[len(q)-1].Exploration
	}
	x := &Exploration{FirstAttempt: d.Attempts + 1, Started: now, Main: base.Main, Arm: "common"}
	var control, assisted *Candidate
	for i, c := range cs {
		if c.Main != base.Main {
			continue
		}
		if pr, _ := d.priority(c, now); pr != priority {
			continue
		}
		x.Eligible++
		if rand.IntN(x.Eligible) == 0 {
			control = &cs[i]
		}
		if _, ok := git.recentSuccess(c.ID, now); ok {
			x.WithGit++
			if rand.IntN(x.WithGit) == 0 {
				assisted = &cs[i]
			}
		}
	}
	selected := base
	if x.WithGit > 0 && x.WithGit < x.Eligible {
		d.assign(x, guidedFirst)
		selected = control
		if x.Arm == "guided" {
			selected = assisted
		}
	}
	if at, ok := git.recentSuccess(selected.ID, now); ok {
		x.GitAt = &at
	}
	return selected, x
}
