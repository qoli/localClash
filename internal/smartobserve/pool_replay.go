package smartobserve

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"localclash/internal/logarchive"
	"localclash/internal/poolcontract"
	"localclash/internal/poolprepare"
)

// Only a successful first read or a positive UDP first response counts.
// Compare the exit that actually delivered, never a hypothetical substitute.
type PoolCoverage struct {
	Recorded           RecordedPoolCoverage `json:"recorded_pool_deliveries"`
	Limit              int                  `json:"limit"`
	HistorySlots       int                  `json:"history_slots"`
	Selected           int                  `json:"selected_endpoint_rounds"`
	Unmeasured         int                  `json:"unmeasured_endpoint_rounds"`
	Proven             int                  `json:"proven_endpoint_rounds"`
	Reserved           int                  `json:"history_reservations"`
	Promoted           int                  `json:"history_promotions"`
	PromotedDeliveries int                  `json:"deliveries_on_promoted_exits"`
	Retained           int                  `json:"retained_deliveries"`
	MissedTCP          int                  `json:"excluded_tcp"`
	MissedUDP          int                  `json:"excluded_udp"`
	MissedExits        int                  `json:"distinct_excluded_endpoints"`
	AffectedRounds     int                  `json:"affected_rounds"`
	PeakExcluded       int                  `json:"max_excluded_in_one_round"`
}

// RecordedPoolCoverage is independent of the simulated baseline membership.
// Otherwise a new policy could discard a previously used exit and make its
// own coverage look perfect by removing the delivery from the denominator.
type RecordedPoolCoverage struct {
	Retained  int `json:"retained"`
	MissedTCP int `json:"excluded_tcp"`
	MissedUDP int `json:"excluded_udp"`
	Promoted  int `json:"on_promoted_exits"`
}

type PoolReplay struct {
	SchemaVersion  int            `json:"schema_version"`
	Lag            string         `json:"health_lag"`
	Margin         string         `json:"margin"`
	Samples        int            `json:"samples"`
	Rounds         int            `json:"comparable_rounds"`
	Skipped        map[string]int `json:"skipped"`
	MissingWeights int            `json:"rounds_without_weights"`
	KnownCF        int            `json:"rounds_with_cf_history"`
	Bounded        int            `json:"rounds_bounded_by_membership"`
	MissingCF      int            `json:"full_rounds_without_cf_history"`
	DurationMS     int64          `json:"observed_ms"`
	Actual         int            `json:"actual_endpoint_rounds"`
	Overlap        int            `json:"baseline_overlap"`
	Unknown        int            `json:"delivery_outside_recorded_pool"`
	Mismatch       int            `json:"delivery_outside_baseline"`
	TCP            int            `json:"tcp_first_reads"`
	UDP            int            `json:"udp_first_replies"`
	Endpoints      int            `json:"distinct_delivering_endpoints"`
	Cases          []PoolCoverage `json:"cases"`
	Limitations    []string       `json:"limitations"`
}

type poolDelivery struct {
	at      time.Time
	nameKey string
	network string
}
type poolEvidence struct {
	updates, gaps []time.Time
	deliveries    []poolDelivery
}

var automaticTCP = regexp.MustCompile(`^\[SmartTiming\] phase=\[first-read\] trace=\[([a-f0-9]+)-[a-f0-9]+\] group=\[` + regexp.QuoteMeta(poolcontract.AutomaticGroup) + `\] node=\[(.*?)\] target=\[.* error=\[none\]$`)

func readPoolEvidence(dir string) (poolEvidence, error) {
	var facts poolEvidence
	type udpFlow struct {
		opened, reply time.Time
		node          string
	}
	udp := map[string]udpFlow{}
	tcp := map[string]bool{}
	err := readReplayArchive(dir, func(r logarchive.Record, source string) error {
		if r.Kind == "gap" {
			facts.gaps = append(facts.gaps, r.ReceivedAt)
			return nil
		}
		if r.Kind != "log" {
			return nil
		}
		msg := r.Message
		switch {
		case msg == "[Provider] "+poolcontract.Automatic().Provider+"'s content update":
			facts.updates = append(facts.updates, r.ReceivedAt)
		case strings.HasPrefix(msg, "[SmartTiming] phase=[first-read] "):
			m := automaticTCP.FindStringSubmatch(msg)
			if m == nil {
				return nil
			}
			ready, err := strconv.ParseInt(m[1], 16, 64)
			if err != nil {
				return fmt.Errorf("invalid TCP ready clock at %s", source)
			}
			// The trace is generated from stream-ready Unix nanoseconds plus a sequence.
			id, _, _ := strings.Cut(msg, " group=[")
			if !tcp[id] {
				facts.deliveries = append(facts.deliveries, poolDelivery{time.Unix(0, ready), poolprepare.AutomaticNameKey(m[2]), "tcp"})
				tcp[id] = true
			}
		case strings.HasPrefix(msg, Prefix):
			var e Event
			if err := json.Unmarshal([]byte(msg[len(Prefix):]), &e); err != nil {
				return fmt.Errorf("invalid UDP observation at %s", source)
			}
			if e.Group != poolcontract.AutomaticGroup || e.Network != "udp" || (e.Event != "first_reply" && e.Event != "association_opened") {
				return nil
			}
			flow := udp[e.FlowID]
			if e.SchemaVersion != 1 || e.At.IsZero() || e.Node == "" || e.FlowID == "" || (flow.node != "" && flow.node != e.Node) {
				return fmt.Errorf("invalid UDP identity or clock at %s", source)
			}
			flow.node = e.Node
			if e.Event == "association_opened" {
				flow.opened = e.At
			} else if e.DownloadedBytes != nil && *e.DownloadedBytes > 0 {
				flow.reply = e.At
			}
			udp[e.FlowID] = flow
		}
		return nil
	})
	if err != nil {
		return facts, err
	}
	for _, flow := range udp {
		if !flow.opened.IsZero() && !flow.reply.Before(flow.opened) {
			facts.deliveries = append(facts.deliveries, poolDelivery{flow.opened, poolprepare.AutomaticNameKey(flow.node), "udp"})
		}
	}
	slices.SortFunc(facts.deliveries, func(a, b poolDelivery) int { return a.at.Compare(b.at) })
	slices.SortFunc(facts.updates, time.Time.Compare)
	slices.SortFunc(facts.gaps, time.Time.Compare)
	return facts, nil
}

// Match the publication to the independent controller log. Skip across gaps,
// missing boundaries and long intervals instead of carrying old membership.
func (e poolEvidence) window(s poolprepare.AutomaticSample, margin time.Duration) (time.Time, time.Time, string) {
	at := s.ProviderAt
	if s.HealthAt.Sub(at).Abs() > 5*time.Second {
		return at, at, "late_inventory"
	}
	i := sort.Search(len(e.updates), func(i int) bool { return !e.updates[i].Before(at.Add(-3 * time.Second)) })
	if i >= len(e.updates) || e.updates[i].After(at.Add(3*time.Second)) {
		return at, at, "unconfirmed_publication"
	}
	if i+1 >= len(e.updates) || e.updates[i+1].Sub(at) > 67*time.Second {
		return at, at, "missing_next_publication"
	}
	next := e.updates[i+1]
	g := sort.Search(len(e.gaps), func(i int) bool { return !e.gaps[i].Before(at) })
	if g < len(e.gaps) && e.gaps[g].Before(next) {
		return at, at, "archive_gap"
	}
	start, end := at.Add(margin), next.Add(-margin)
	if start.Before(s.CapturedAt) {
		start = s.CapturedAt
	}
	if !end.After(start) {
		return at, at, "empty_window"
	}
	return start, end, ""
}

func ReplayPools(dir, samples string, lag, margin time.Duration) (PoolReplay, error) {
	r := PoolReplay{SchemaVersion: 1, Lag: lag.String(), Margin: margin.String(), Skipped: map[string]int{}, Limitations: []string{
		"Conditional coverage of observed successful exits only. Exclusion does not imply failure or predict a replacement.",
		"Recorded pool deliveries include all matched actual members, even outside the simulated baseline. The original coverage fields use their intersection with the baseline.",
		"Each policy uses the actual previous membership and the same sampled weights and delivery counters. The health cutoff approximates selection time.",
		"Without CF verdicts, under-filled pools are bounded by recorded membership. Full pools with missing verdicts may include unobserved exclusions.",
		"Requires copied developer logs with provider updates and first-read traces. Gaps and missing boundaries exclude rounds.",
	}}
	if dir == "" || samples == "" || lag < 0 || lag > 5*time.Second || margin < 0 || margin >= 30*time.Second {
		return r, errors.New("pool replay requires samples, an archive, health lag 0..5s and margin 0..<30s")
	}
	f, err := os.Open(samples)
	if err != nil {
		return r, err
	}
	defer f.Close()
	facts, err := readPoolEvidence(dir)
	if err != nil {
		return r, err
	}
	dec := json.NewDecoder(f)
	var prev poolprepare.AutomaticSample
	var missed []map[string]bool
	exits := map[string]bool{}
	for {
		var s poolprepare.AutomaticSample
		err := dec.Decode(&s)
		if errors.Is(err, io.EOF) {
			break
		}
		r.Samples++
		if err != nil {
			return r, fmt.Errorf("invalid automatic sample %d: %w", r.Samples, err)
		}
		if err := s.Validate(); err != nil {
			return r, fmt.Errorf("sample %d: %w", r.Samples, err)
		}
		if !s.ProviderAt.After(prev.ProviderAt) {
			return r, errors.New("automatic samples must be in increasing provider order")
		}
		last := prev
		prev = s
		prev.Proxies = nil
		if s.Revision != last.Revision || s.ProviderAt.Sub(last.ProviderAt) > 67*time.Second {
			r.Skipped["warmup"]++
			continue
		}
		start, end, reason := facts.window(s, margin)
		if reason != "" {
			r.Skipped[reason]++
			continue
		}
		cases, err := s.CompareAutomatic(last.Members, lag)
		if errors.Is(err, poolprepare.ErrNoHealthHistory) {
			r.Skipped["no_health"]++
			continue
		}
		if err != nil {
			return r, err
		}
		ids := make(map[string]string, len(s.Proxies))
		for _, proxy := range s.Proxies {
			ids[proxy.Key] = proxy.Endpoint
		}
		actual := map[string]bool{}
		for _, key := range s.Members {
			actual[ids[key]] = true
		}
		r.Rounds++
		switch {
		case s.CFHistoryKnown:
			r.KnownCF++
		case s.BoundByMembership():
			r.Bounded++
		default:
			r.MissingCF++
		}
		if !s.WeightsLoaded {
			r.MissingWeights++
		}
		r.DurationMS += end.Sub(start).Milliseconds()
		r.Actual += len(actual)
		baseline := cases[0].Endpoints
		for id := range actual {
			if baseline[id] {
				r.Overlap++
			}
		}
		for i, c := range cases {
			if len(r.Cases) <= i {
				r.Cases = append(r.Cases, PoolCoverage{Limit: c.Limit, HistorySlots: c.HistorySlots})
				missed = append(missed, map[string]bool{})
			}
			t := &r.Cases[i]
			t.Selected += len(c.Endpoints)
			t.Unmeasured += c.Unmeasured
			t.Proven += c.Proven
			t.Reserved += c.Reserved
			t.Promoted += len(c.Promoted)
		}
		excluded := make([]int, len(cases))
		begin := sort.Search(len(facts.deliveries), func(i int) bool { return !facts.deliveries[i].at.Before(start) })
		for _, v := range facts.deliveries[begin:] {
			if !v.at.Before(end) {
				break
			}
			id := ids[v.nameKey]
			if !actual[id] {
				r.Unknown++
				continue
			}
			for i, c := range cases {
				observed := &r.Cases[i].Recorded
				if c.Endpoints[id] {
					observed.Retained++
					if c.Promoted[id] {
						observed.Promoted++
					}
				} else if v.network == "tcp" {
					observed.MissedTCP++
				} else {
					observed.MissedUDP++
				}
			}
			if !baseline[id] {
				r.Mismatch++
				continue
			}
			exits[id] = true
			if v.network == "tcp" {
				r.TCP++
			} else {
				r.UDP++
			}
			for i, c := range cases {
				t := &r.Cases[i]
				if c.Endpoints[id] {
					t.Retained++
					if c.Promoted[id] {
						t.PromotedDeliveries++
					}
					continue
				}
				if v.network == "tcp" {
					t.MissedTCP++
				} else {
					t.MissedUDP++
				}
				missed[i][id] = true
				excluded[i]++
				t.PeakExcluded = max(t.PeakExcluded, excluded[i])
				if excluded[i] == 1 {
					t.AffectedRounds++
				}
			}
		}
	}
	if r.Samples == 0 {
		return r, errors.New("no automatic samples")
	}
	r.Endpoints = len(exits)
	for i := range r.Cases {
		r.Cases[i].MissedExits = len(missed[i])
	}
	return r, nil
}
