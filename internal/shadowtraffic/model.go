// Package shadowtraffic observes Smart traffic and explores fixed public
// resources. Recommendations are local evidence, never router instructions.
package shadowtraffic

import (
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
	"time"

	"localclash/internal/poolcontract"
	"localclash/internal/smartobserve"
)

const (
	schema       = 1
	demandTTL    = 10 * time.Minute
	freshness    = 15 * time.Minute
	confirmGap   = 200 * time.Second
	pollInterval = 5 * time.Second
	probeTimeout = 5 * time.Second
	retention    = 7 * 24 * time.Hour
	maxTransfer  = 64 << 10
)

type Policy struct {
	ValidatePredictions     bool             `json:"validate_predictions"`
	CrossHostExperiment     bool             `json:"cross_host_experiment,omitempty"`
	PrioritizeConfirmations bool             `json:"prioritize_confirmations,omitempty"`
	Enabled                 bool             `json:"enabled"`
	Hosts                   []string         `json:"hosts"`
	DailyBytes              int64            `json:"daily_bytes"`
	HostDailyBytes          map[string]int64 `json:"host_daily_bytes,omitempty"`
	IntervalSeconds         int              `json:"interval_seconds"`
	Concurrency             int              `json:"concurrency"`
}

func ReadPolicy(r io.Reader) (Policy, error) {
	p := Policy{DailyBytes: 25 << 20, IntervalSeconds: 30, Concurrency: 1}
	dec := json.NewDecoder(r)
	dec.DisallowUnknownFields()
	if dec.Decode(&p) != nil || dec.Decode(new(any)) != io.EOF {
		return Policy{}, errors.New("invalid shadow policy JSON")
	}
	if !p.Enabled {
		return Policy{}, errors.New("shadow exploration is disabled")
	}
	if len(p.Hosts) == 0 || len(p.Hosts) > len(profiles) || p.DailyBytes < maxTransfer || p.DailyBytes > 1<<30 || p.IntervalSeconds < 10 || p.IntervalSeconds > 600 || p.Concurrency < 1 || p.Concurrency > 2 {
		return Policy{}, errors.New("invalid shadow hosts or budget")
	}
	for i, h := range p.Hosts {
		if _, ok := profiles[h]; !ok || slices.Contains(p.Hosts[:i], h) {
			return Policy{}, errors.New("unsupported or duplicate shadow host")
		}
	}
	for h, limit := range p.HostDailyBytes {
		if !slices.Contains(p.Hosts, h) || limit < maxTransfer || limit > p.DailyBytes {
			return Policy{}, errors.New("invalid shadow host budget")
		}
	}
	if p.CrossHostExperiment && (!slices.Contains(p.Hosts, gitHost) || !slices.Contains(p.Hosts, rawHost)) {
		return Policy{}, errors.New("cross-host experiment requires GitHub and GitHub Raw")
	}
	return p, nil
}

// Demand deliberately drops source addresses, paths, node names and credentials.
type Demand struct {
	Host, Endpoint, ID string
	Start, At          time.Time
	Download           int64
}

func (p Policy) Parse(message string, now time.Time) (Demand, bool) {
	if !p.Enabled || !strings.HasPrefix(message, smartobserve.TrafficPrefix) {
		return Demand{}, false
	}
	e, err := smartobserve.Parse(message, now, "live", "")
	if err != nil || e == nil || e.Traffic == nil || e.Network != "tcp" || e.Traffic.EndpointID == "" || len(e.Traffic.Chains) < 2 || !slices.Contains(e.Traffic.Chains[1:], poolcontract.AutomaticGroup) {
		return Demand{}, false
	}
	host := strings.ToLower(strings.TrimSuffix(e.Destination, "."))
	if !slices.Contains(p.Hosts, host) {
		return Demand{}, false
	}
	d := Demand{Host: host, Endpoint: e.Traffic.EndpointID, ID: e.ID}
	for _, w := range e.Traffic.Windows {
		if w.At.After(now) || !w.Start.Before(w.At) || now.Sub(w.At) >= demandTTL || w.Upload == 0 && w.Download == 0 {
			continue
		}
		if d.Start.IsZero() || w.Start.Before(d.Start) {
			d.Start = w.Start
		}
		if w.At.After(d.At) {
			d.At = w.At
		}
		d.Download += w.Download
	}
	return d, !d.At.IsZero()
}

type Result struct {
	// Retain the initial assignment through confirmation and worker restarts.
	Exploration *Exploration `json:"exploration,omitempty"`
	Main        bool         `json:"in_main"`
	At          time.Time    `json:"at"`
	Outcome     string       `json:"outcome"`
	Status      int          `json:"http_status,omitempty"`
	ConnectMS   int64        `json:"connect_ms,omitempty"`
	TLSMS       int64        `json:"tls_ms,omitempty"`
	FirstByteMS int64        `json:"first_byte_ms,omitempty"`
	ElapsedMS   int64        `json:"elapsed_ms"`
	BodyBytes   int          `json:"body_bytes"`
	Bytes       int64        `json:"tls_bytes"`
}

type Choice struct {
	Endpoint string    `json:"endpoint_id"`
	Main     bool      `json:"in_main"`
	MeanMS   int64     `json:"mean_ms"`
	Expires  time.Time `json:"expires_at"`
}
type Ranking struct {
	At     time.Time `json:"as_of"`
	Main   *Choice   `json:"main,omitempty"`
	Across *Choice   `json:"across,omitempty"`
}
type Comparison struct {
	Start     time.Time `json:"window_start"`
	At        time.Time `json:"window_end"`
	ID        string    `json:"sample_id"`
	Actual    string    `json:"actual_endpoint_id"`
	Download  int64     `json:"actual_download_bytes"`
	Ranking   Ranking   `json:"prior_recommendations"`
	Agreement string    `json:"across_agreement"`
}

type Counts struct {
	Same      int `json:"same"`
	Different int `json:"different"`
	Unknown   int `json:"unknown"`
	Outside   int `json:"outside_recommendations"`
}

func (c *Counts) add(actual string, choice *Choice) {
	if choice == nil {
		c.Unknown++
		return
	}
	if !choice.Main {
		c.Outside++
	}
	if actual == choice.Endpoint {
		c.Same++
	} else {
		c.Different++
	}
}

type Summary struct {
	Main   Counts `json:"main"`
	Across Counts `json:"across"`
}
type Destination struct {
	OpenBlocks  map[string]AllocationBlock `json:"open_exploration_blocks,omitempty"`
	Trial       *Trial                     `json:"trial,omitempty"`
	LastTrial   time.Time                  `json:"last_trial,omitempty"`
	Cooldown    map[string]time.Time       `json:"cooldown,omitempty"`
	Summary     *Summary                   `json:"comparison_summary,omitempty"`
	Profile     string                     `json:"profile"`
	LastDemand  time.Time                  `json:"last_demand"`
	LastAttempt time.Time                  `json:"last_attempt"`
	PausedUntil time.Time                  `json:"paused_until"`
	Attempts    int                        `json:"attempts"`
	Quality     map[string][]Result        `json:"quality_by_endpoint"`
	Ranking     Ranking                    `json:"recommendations"`
	Previous    []Ranking                  `json:"previous,omitempty"`
	Comparisons []Comparison               `json:"comparisons"`
}
type State struct {
	Version       int                     `json:"schema_version"`
	Day           string                  `json:"utc_day"`
	Charged       int64                   `json:"charged_bytes"`
	ChargedByHost map[string]int64        `json:"charged_bytes_by_host,omitempty"`
	LastBatch     time.Time               `json:"last_batch"`
	Hosts         map[string]*Destination `json:"hosts"`
}

func (s *State) prepare(p Policy, now time.Time) {
	day := now.UTC().Format(time.DateOnly)
	rollover := day > s.Day
	if rollover {
		s.Day = day
		s.Charged = 0
		s.ChargedByHost = nil
	}
	if s.ChargedByHost == nil {
		s.ChargedByHost = make(map[string]int64)
	}
	for h := range s.Hosts {
		if !slices.Contains(p.Hosts, h) {
			delete(s.Hosts, h)
		}
	}
	for _, h := range p.Hosts {
		d := s.Hosts[h]
		if d == nil || d.Profile != profiles[h].name {
			d = &Destination{Profile: profiles[h].name, Quality: map[string][]Result{}}
			s.Hosts[h] = d
		}
		if rollover || (p.Enabled && !p.CrossHostExperiment) {
			d.OpenBlocks = nil
		}
		for id, until := range d.Cooldown {
			if !now.Before(until) {
				delete(d.Cooldown, id)
			}
		}
		for id, q := range d.Quality {
			q = slices.DeleteFunc(q, func(r Result) bool { return now.Sub(r.At) > retention })
			d.Quality[id] = q
			if len(q) == 0 {
				delete(d.Quality, id)
			}
		}
		d.Comparisons = slices.DeleteFunc(d.Comparisons, func(c Comparison) bool { return now.Sub(c.At) > retention })
		d.Previous = slices.DeleteFunc(d.Previous, func(r Ranking) bool { return now.Sub(r.At) > freshness+demandTTL })
	}
}

func (r Ranking) valid(at time.Time) Ranking {
	if r.At.After(at) {
		return Ranking{}
	}
	if r.Main != nil && !at.Before(r.Main.Expires) {
		r.Main = nil
	}
	if r.Across != nil && !at.Before(r.Across.Expires) {
		r.Across = nil
	}
	return r
}

func (d *Destination) observe(v Demand) bool {
	if v.At.Before(d.LastDemand.Add(-demandTTL)) {
		return false
	}
	for _, c := range d.Comparisons {
		if c.ID == v.ID {
			return false
		}
	}
	if v.At.After(d.LastDemand) {
		d.LastDemand = v.At
	}
	prior := d.Ranking
	for i := len(d.Previous) - 1; i >= 0 && prior.At.After(v.Start); i-- {
		prior = d.Previous[i]
	}
	prior = prior.valid(v.Start)
	agreement := "unknown"
	if prior.Across != nil {
		agreement = "different"
		if prior.Across.Endpoint == v.Endpoint {
			agreement = "same"
		}
	}
	d.Comparisons = append(d.Comparisons, Comparison{v.Start, v.At, v.ID, v.Endpoint, v.Download, prior, agreement})
	if len(d.Comparisons) > 128 {
		d.Comparisons = d.Comparisons[1:]
	}
	return true
}
