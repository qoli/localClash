package smartobserve

import (
	"errors"
	"localclash/internal/smartexternal"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"
)

type Filter struct {
	Since          time.Time     `json:"since,omitempty"`
	Until          time.Time     `json:"until,omitempty"`
	Group          string        `json:"group,omitempty"`
	Node           string        `json:"node,omitempty"`
	Target         string        `json:"target,omitempty"`
	Network        string        `json:"network,omitempty"`
	CoreVersion    string        `json:"core_version,omitempty"`
	SourceIP       string        `json:"source_ip,omitempty"`
	Service        string        `json:"service,omitempty"`
	RewardHalfLife time.Duration `json:"-"`
	IncludeEvents  bool          `json:"-"`
}

type Summary struct {
	Group                  string            `json:"group"`
	Node                   string            `json:"node"`
	NodeFingerprint        string            `json:"node_fingerprint,omitempty"`
	CoreVersion            string            `json:"core_version"`
	Target                 string            `json:"target"`
	Destination            string            `json:"destination"`
	Network                string            `json:"network"`
	AddressFamily          string            `json:"address_family,omitempty"`
	FirstAt                time.Time         `json:"first_at"`
	LastAt                 time.Time         `json:"last_at"`
	EvidenceAge            string            `json:"evidence_age"`
	ObservedAssociations   *uint64           `json:"observed_associations"`
	ObservedSentFlows      *uint64           `json:"observed_sent_flows"`
	ObservedRepliedFlows   *uint64           `json:"observed_replied_flows"`
	ObservedNoReplyFlows   *uint64           `json:"observed_no_reply_flows"`
	ObservedClosedFlows    *uint64           `json:"observed_closed_flows"`
	ObservedLateReplyFlows *uint64           `json:"observed_late_reply_flows"`
	CooldownEvents         uint64            `json:"cooldown_events"`
	Bandwidth              *BandwidthSummary `json:"bandwidth,omitempty"`
	AttemptTotal           *uint64           `json:"attempt_total"`
	Missing                []string          `json:"missing"`
}

type Result struct {
	HistoryState             string             `json:"history_state"`
	AvailableSince           *time.Time         `json:"available_since,omitempty"`
	AvailableUntil           *time.Time         `json:"available_until,omitempty"`
	ShadowQuality            ShadowQuality      `json:"shadow_quality"`
	SchemaVersion            int                `json:"schema_version"`
	GeneratedAt              time.Time          `json:"generated_at"`
	LastPoll                 *Poll              `json:"last_poll"`
	Filter                   Filter             `json:"filter"`
	Rows                     []Summary          `json:"rows"`
	Coverage                 []Event            `json:"coverage"`
	Gaps                     []Event            `json:"gaps"`
	Events                   []Event            `json:"events,omitempty"`
	CoverageComplete         bool               `json:"coverage_complete"`
	Limitations              []string           `json:"limitations"`
	ServiceBandwidth         []ServiceBandwidth `json:"service_bandwidth"`
	TrafficGaps              []TrafficGap       `json:"traffic_gaps"`
	UnattributedTrafficParts uint64             `json:"unattributed_traffic_parts"`
	RewardPolicy             RewardPolicy       `json:"reward_policy"`
	BandwidthRewards         []BandwidthReward  `json:"bandwidth_rewards"`
	MinuteSummaries          []MinuteSummary    `json:"minute_summaries,omitempty"`
	SummaryTrafficGaps       []TrafficGap       `json:"summary_traffic_gaps,omitempty"`
}

func Query(dir string, filter Filter, now time.Time) (Result, error) {
	policy, err := rewardPolicy(filter.RewardHalfLife)
	if err != nil {
		return Result{}, err
	}
	result := Result{SchemaVersion: SchemaVersion, GeneratedAt: now, Filter: filter, Rows: []Summary{}, Coverage: []Event{}, Gaps: []Event{},
		ServiceBandwidth: []ServiceBandwidth{}, TrafficGaps: []TrafficGap{},
		RewardPolicy: policy, BandwidthRewards: []BandwidthReward{},
		Limitations: []string{"legacy controller log stream has no sequence numbers; total attempts and complete coverage are unknown", "no new log is not evidence of recovery", "observed no-reply threshold does not establish final connection failure", "throughput measures delivered payload, not link capacity or application demand; legacy phases can describe the same signal", "service traffic uses aligned approximately one-second windows; peaks are measured window means, not sub-second maxima", "no-download duration means sampled windows with tracked connections and no received payload; it does not prove an application stall", "source IP identifies the source visible to the router, not a permanent physical device; domain grouping does not prove application identity"}}
	result.Limitations = append(result.Limitations,
		"bandwidth rewards are advisory query results, not Smart weights; the default one-hour half-life is an adjustable initial model choice",
		"a reported full chain is scoped to its runtime and is not a configuration fingerprint; do not transfer rewards between changed node configurations",
		"positive source duration sums source-window durations, not wall time or proven saturation; future sample times and incomplete batches receive no bonus")
	result.HistoryState = "no_retained_data"
	if !hasObservationStore(dir) {
		for _, file := range []string{"storage-layout.json", "observations.db"} {
			if _, lookup := os.Stat(filepath.Join(dir, file)); lookup != nil && !errors.Is(lookup, os.ErrNotExist) {
				return result, lookup
			}
		}
		result.Limitations = append(result.Limitations, "No developer history retained. Live scoring is memory-only, missing history does not imply zero traffic.")
		return result, nil
	}
	include := func(at time.Time) {
		if at.IsZero() {
			return
		}
		if result.AvailableSince == nil || at.Before(*result.AvailableSince) {
			result.AvailableSince = &at
		}
		if result.AvailableUntil == nil || at.After(*result.AvailableUntil) {
			result.AvailableUntil = &at
		}
		result.HistoryState = "retained"
	}
	err = withStore(dir, false, func(s *store) error {
		var auditParts []DecisionRecord
		since := filter.Since
		if !since.IsZero() {
			since = since.Add(-smartexternal.Lifetime)
		}
		if filter.IncludeEvents {
			if err := s.visit(since, filter.Until, func(e Event) error {
				if e.Decision != nil {
					auditParts = append(auditParts, *e.Decision)
				}
				return nil
			}); err != nil {
				return err
			}
		}
		audits, _ := assembleDecisions(auditParts)
		decisions := map[string]*RewardDecision{}
		for i := range audits {
			d := &audits[i]
			decisions[decisionKey(d.Identity, d.Revision, d.EntryID)] = d
		}
		if err := queryMinuteSummaries(s, dir, filter, now, &result); err != nil {
			return err
		}
		for _, m := range result.MinuteSummaries {
			include(m.Minute)
		}
		result.LastPoll = s.lastPoll
		rows := map[string]*Summary{}
		flows := map[string]map[string]map[string]time.Time{}
		var requestServices *serviceResolver
		visitErr := s.visit(filter.Since, filter.Until, func(e Event) error {
			include(e.At)
			if e.ExternalReward != nil && e.Event == "external_reward_selected" {
				id := smartexternal.Identity{RuntimeID: e.RuntimeID, ConfigurationID: e.ConfigurationID, CoreVersion: e.CoreVersion}
				e.ExternalReward.DecisionEvidence = decisions[decisionKey(id, e.ExternalReward.Revision, e.ExternalReward.EntryID)]
				if d := e.ExternalReward.DecisionEvidence; d != nil {
					if !d.InSnapshot {
						e.ExternalReward.DecisionEvidence = nil
						e.Missing = append(e.Missing, "entry_not_in_snapshot")
					} else if d.At.After(e.At) {
						e.ExternalReward.DecisionEvidence = nil
						e.Missing = append(e.Missing, "decision_clock_after_selection")
					}
				}
				if e.ExternalReward.DecisionEvidence == nil && filter.IncludeEvents {
					e.Missing = append(e.Missing, "reward_decision_evidence")
				}
			}
			if e.Traffic != nil {
				return nil
			}
			if !filter.Since.IsZero() && e.At.Before(filter.Since) || !filter.Until.IsZero() && !e.At.Before(filter.Until) {
				return nil
			}
			if e.Event == "gap" {
				return nil
			}
			if e.Event == "coverage" || e.Event == "stream_state" {
				return nil
			}
			if filter.Group != "" && e.Group != filter.Group || filter.Node != "" && e.Node != filter.Node || filter.Target != "" && e.Target != filter.Target && e.Destination != filter.Target || filter.Network != "" && e.Network != filter.Network || filter.CoreVersion != "" && e.CoreVersion != filter.CoreVersion {
				return nil
			}
			service := ""
			if e.Decision != nil {
				service = e.Decision.Service
			}
			if e.ExternalReward != nil && e.ExternalReward.DecisionEvidence != nil {
				d := e.ExternalReward.DecisionEvidence
				service = d.Service
				// A Host used to score this exit is evidence, not the service
				// requested by a later connection that consumes its weight.
				if !slices.Contains(d.Hosts, e.Destination) {
					if requestServices == nil {
						resolver, err := loadServiceResolver(dir)
						if err != nil {
							return err
						}
						requestServices = &resolver
					}
					service, _ = requestServices.resolve(e.Destination)
				}
			}
			if filter.SourceIP != "" && e.SourceIP != filter.SourceIP || filter.Service != "" && service != filter.Service {
				return nil
			}
			if filter.IncludeEvents {
				result.Events = append(result.Events, e)
			}
			// External advice observations are not UDP attempts or throughput phases.
			if e.ExternalReward != nil || e.Decision != nil || e.Manifest != nil {
				return nil
			}
			key := digest([]string{e.Group, e.Node, e.NodeFingerprint, e.CoreVersion, e.Target, e.Destination, e.Network, e.AddressFamily})
			r := rows[key]
			if r == nil {
				r = &Summary{Group: e.Group, Node: e.Node, NodeFingerprint: e.NodeFingerprint, CoreVersion: e.CoreVersion, Target: e.Target, Destination: e.Destination, Network: e.Network, AddressFamily: e.AddressFamily, FirstAt: e.At, LastAt: e.At, Missing: []string{"attempt_total", "complete_coverage"}}
				rows[key] = r
			}
			if e.At.Before(r.FirstAt) {
				r.FirstAt = e.At
			}
			if e.At.After(r.LastAt) {
				r.LastAt = e.At
			}
			if e.Event == "cooldown" {
				r.CooldownEvents++
			}
			if e.Bandwidth != nil {
				if r.Bandwidth == nil {
					r.Bandwidth = &BandwidthSummary{}
				}
				r.Bandwidth.observe(e)
			}
			if e.FlowID != "" && e.Bandwidth == nil {
				if flows[key] == nil {
					flows[key] = map[string]map[string]time.Time{}
				}
				if flows[key][e.FlowID] == nil {
					flows[key][e.FlowID] = map[string]time.Time{}
				}
				flows[key][e.FlowID][e.Event] = e.At
			}
			return nil
		})
		if visitErr != nil {
			return visitErr
		}
		if err := queryServiceTraffic(s, dir, filter, now, &result); err != nil {
			return err
		}
		shadow, err := queryShadowQuality(s, dir, filter, now)
		if err != nil {
			return err
		}
		result.ShadowQuality = shadow
		if err := s.visitStatus(func(e Event) error {
			end := e.At
			if e.RangeEnd != nil {
				end = *e.RangeEnd
			}
			if !filter.Since.IsZero() && end.Before(filter.Since) || !filter.Until.IsZero() && !e.At.Before(filter.Until) {
				return nil
			}
			if e.Event == "gap" {
				result.Gaps = append(result.Gaps, e)
			} else {
				result.Coverage = append(result.Coverage, e)
			}
			return nil
		}); err != nil {
			return err
		}

		for key, r := range rows {
			r.EvidenceAge = now.Sub(r.LastAt).String()
			if r.CoreVersion == "" {
				r.Missing = append(r.Missing, "core_version")
			}
			if r.NodeFingerprint == "" {
				r.Missing = append(r.Missing, "node_fingerprint")
			}
			if len(flows[key]) > 0 {
				var opened, sent, replied, noReply, closed, late uint64
				for _, f := range flows[key] {
					if !f["association_opened"].IsZero() {
						opened++
					}
					if !f["first_write"].IsZero() {
						sent++
					}
					if !f["first_reply"].IsZero() {
						replied++
					}
					if !f["no_reply"].IsZero() {
						noReply++
					}
					if !f["association_closed"].IsZero() {
						closed++
					}
					if !f["no_reply"].IsZero() && f["first_reply"].After(f["no_reply"]) {
						late++
					}
				}
				r.ObservedAssociations = &opened
				r.ObservedSentFlows = &sent
				r.ObservedRepliedFlows = &replied
				r.ObservedNoReplyFlows = &noReply
				r.ObservedClosedFlows = &closed
				r.ObservedLateReplyFlows = &late
			} else {
				r.Missing = append(r.Missing, "flow_lifecycle", "sent_and_reply_samples")
			}
			result.Rows = append(result.Rows, *r)
		}
		return nil
	})
	rowKey := func(r Summary) string {
		return strings.Join([]string{r.Group, r.Node, r.CoreVersion, r.Target, r.Destination, r.Network, r.AddressFamily, r.NodeFingerprint}, "\x00")
	}
	sort.Slice(result.Rows, func(i, j int) bool { return rowKey(result.Rows[i]) < rowKey(result.Rows[j]) })
	less := func(events []Event) {
		sort.Slice(events, func(i, j int) bool {
			if events[i].At.Equal(events[j].At) {
				return events[i].ID < events[j].ID
			}
			return events[i].At.Before(events[j].At)
		})
	}
	less(result.Events)
	less(result.Gaps)
	less(result.Coverage)
	if result.HistoryState == "no_retained_data" {
		result.Limitations = append(result.Limitations, "No retained evidence in this window. Missing history does not imply zero traffic.")
	}
	return result, err
}
