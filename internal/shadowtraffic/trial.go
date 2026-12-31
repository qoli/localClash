package shadowtraffic

import (
	"math/rand/v2"
	"time"
)

// Hold out two subsequent requests from training. Each consumes a normal
// scheduling slot. Freeze identity, forecast and order before either runs.
type Trial struct {
	Sample   string    `json:"sample_id"`
	Start    time.Time `json:"started_at"`
	Actual   string    `json:"actual_endpoint_id"`
	Forecast Choice    `json:"forecast"`
	First    string    `json:"first_endpoint_id"`
	Second   bool      `json:"second"`
}

func (t *Trial) pending(now time.Time, interval time.Duration) bool {
	return t != nil && !t.Second && !t.Start.After(now) && now.Sub(t.Start) <= 2*interval+10*time.Second && now.Before(t.Forecast.Expires)
}

func (d *Destination) validation(cs []Candidate, now time.Time, interval time.Duration) *Candidate {
	eligible := func(id string) *Candidate {
		if now.Before(d.Cooldown[id]) {
			return nil
		}
		if q := d.Quality[id]; len(q) > 0 {
			last := q[len(q)-1]
			if last.Outcome != "ok" && now.Sub(last.At) < freshness {
				return nil
			}
		}
		for i := range cs {
			if cs[i].ID == id {
				return &cs[i]
			}
		}
		return nil
	}
	if t := d.Trial; t != nil {
		d.Trial = nil
		if !t.pending(now, interval) {
			return nil
		}
		id := t.Actual
		if t.First == id {
			id = t.Forecast.Endpoint
		}
		if c := eligible(id); c != nil {
			t.Second = true
			d.Trial = t
			return c
		}
		return nil
	}
	if now.Sub(d.LastTrial) < max(3*time.Minute, 5*interval) || len(d.Comparisons) == 0 {
		return nil
	}
	v := d.Comparisons[len(d.Comparisons)-1]
	r := v.Ranking.Across
	if r == nil || r.Endpoint == v.Actual || now.Sub(v.At) > 2*time.Minute || !v.At.After(d.LastTrial) || !now.Add(interval+10*time.Second).Before(r.Expires) {
		return nil
	}
	a, b := eligible(v.Actual), eligible(r.Endpoint)
	if a == nil || b == nil {
		return nil
	}
	if rand.IntN(2) == 1 {
		a = b
	}
	d.Trial = &Trial{Sample: v.ID, Start: now, Actual: v.Actual, Forecast: *r, First: a.ID}
	d.LastTrial = now
	return a
}
