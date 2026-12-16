package smartobserve

import (
	"fmt"
	"math"
	"net/netip"
	"sort"
	"strings"
	"time"

	"localclash/internal/smartexternal"
)

// ShadowQuality has no controller representation. Physical delivery rates and
// task deficit fractions have different units and are deliberately not added.
type ShadowQuality struct {
	SchemaVersion     int               `json:"schema_version"`
	Model             string            `json:"model"`
	Mode              string            `json:"mode"`
	PublishesToSmart  bool              `json:"publishes_to_smart"`
	AsOf              time.Time         `json:"as_of"`
	ReportSince       time.Time         `json:"report_since,omitzero"`
	ReportUntil       time.Time         `json:"report_until,omitzero"`
	HostRoleVersion   string            `json:"host_role_version"`
	HostRoleSHA256    string            `json:"host_role_sha256"`
	HostRoleSource    string            `json:"host_role_source"`
	ServiceMapSHA256  string            `json:"service_map_sha256,omitempty"`
	DemandSHA256      string            `json:"demand_evidence_sha256,omitempty"`
	Delivery          []ShadowDelivery  `json:"delivery"`
	Tasks             []ShadowTask      `json:"tasks"`
	Penalties         []ShadowPenalty   `json:"penalties"`
	TrafficGaps       []TrafficGap      `json:"traffic_gaps"`
	ArchiveGaps       []Event           `json:"archive_gaps,omitempty"`
	Withdrawals       []Event           `json:"withdrawal_evidence,omitempty"`
	Unattributed      int               `json:"unattributed_traffic_parts"`
	Changes           []ShadowChange    `json:"changes,omitempty"`
	CapabilityScoring CapabilityScoring `json:"capability_scoring"`
	Limitations       []string          `json:"limitations"`
}

type DeliveryProof struct {
	ID                string          `json:"id"`
	Start             time.Time       `json:"start"`
	At                time.Time       `json:"at"`
	EvidenceAt        time.Time       `json:"evidence_at,omitzero"`
	FreshnessBasis    string          `json:"freshness_basis"`
	ReceivedAt        time.Time       `json:"received_at"`
	Hosts             []string        `json:"hosts"`
	LookbackOnly      bool            `json:"lookback_only"`
	FreshEligible     bool            `json:"fresh_eligible"`
	WithdrawalIDs     []string        `json:"withdrawal_evidence_ids,omitempty"`
	Duration          string          `json:"measured_duration"`
	Ticks             int             `json:"ticks"`
	DownloadBytes     int64           `json:"download_bytes"`
	BytesPerSecond    float64         `json:"bytes_per_second"`
	FirstProducer     uint64          `json:"first_download_producer,omitempty"`
	LastProducer      uint64          `json:"last_download_producer,omitempty"`
	EventIDs          []string        `json:"event_ids"`
	Freshness         RewardFreshness `json:"freshness"`
	ExpiresAt         time.Time       `json:"expires_at"`
	FreshMBPerSecond  float64         `json:"fresh_mb_per_second"`
	CounterBasis      string          `json:"counter_basis"`
	TaskIdentityBasis string          `json:"task_identity_basis"`
}

type DeliveryCurve struct {
	candidates             []DeliveryProof
	Ticks                  int            `json:"ticks"`
	State                  string         `json:"state"`
	ObservedRollingWindows int            `json:"observed_rolling_windows"`
	HistoricalBest         *DeliveryProof `json:"historical_best,omitempty"`
	FreshBest              *DeliveryProof `json:"fresh_best,omitempty"`
	SecondDisjointProducer *DeliveryProof `json:"second_disjoint_producer_demo,omitempty"`
	IndependenceBasis      string         `json:"independence_basis"`
}

type ShadowDelivery struct {
	ID string `json:"id"`
	DeliveryScope
	SourceKind string          `json:"source_kind"`
	Role       string          `json:"role"`
	Hosts      []HostRoleMatch `json:"host_roles"`
	Curves     []DeliveryCurve `json:"delivery_curves"`
	Reasons    []string        `json:"reasons"`
}

type shadowWindow struct {
	TrafficWindow
	received      time.Time
	ids           []string
	hosts         []string
	producerKnown bool
}

type shadowProfile struct {
	row     ShadowDelivery
	windows map[uint64]*shadowWindow
	hosts   map[string]HostRoleMatch
	invalid bool
}

func newShadowQuality(in shadowInputs, at time.Time) ShadowQuality {
	return ShadowQuality{SchemaVersion: 1, Model: "delivery_evidence_v1", Mode: "shadow_only", AsOf: at,
		HostRoleVersion: in.roles.Version, HostRoleSHA256: in.roleHash, HostRoleSource: in.roleSource,
		ServiceMapSHA256: in.resolver.hash, DemandSHA256: in.demandHash,
		Delivery: []ShadowDelivery{}, Tasks: []ShadowTask{}, Penalties: []ShadowPenalty{}, TrafficGaps: []TrafficGap{},
		Limitations: []string{
			"physical delivery rates and signed task deficit fractions are separate shadow measures, not Smart points or changed winners",
			"host roles are candidate workload hints; a host match or low throughput does not establish pending demand",
			"reported payload counters are not independently verified content bytes or available path capacity",
			"1/5/10 producer ticks are observation scales, not calibrated high-bandwidth thresholds or sub-second peaks",
			"missing scope windows remain unknown; observed zero windows are retained; no rolling demonstration crosses a known gap",
			"disjoint producer ranges do not establish independent application tasks; overlapping windows cannot be counted as repeated tasks",
			"loopback, protocols, address families, roles, configurations and complete ordered chains remain separate",
			"role and service mappings are supplied evaluation inputs, not proof of historical mappings",
		}}
}

func deliveryFreshness(at, now time.Time) (RewardFreshness, time.Time) {
	if at.IsZero() {
		return RewardFreshness{EvidenceAge: "unknown_no_positive_delivery"}, time.Time{}
	}
	expires := at.Add(smartexternal.Lifetime)
	f := RewardFreshness{EvidenceAge: now.Sub(at).String()}
	if !now.Before(at) && now.Before(expires) {
		f.Factor = math.Exp2(-now.Sub(at).Seconds() / smartexternal.HalfLife.Seconds())
	}
	return f, expires
}

func sourceKind(source string) string {
	if ip, err := netip.ParseAddr(source); err == nil && ip.IsLoopback() {
		return "router_loopback"
	}
	return "observed_source_ip_not_device_identity"
}

func shadowPartKey(e Event) string {
	return digest([]any{e.CoreVersion, e.Traffic.RuntimeID, e.Traffic.BatchSequence, e.Traffic.PartIndex})
}

func shadowEventFingerprint(e Event) string {
	e.ReceivedAt, e.Source = time.Time{}, ""
	return digest(e)
}

// Duplicate receipts retain their earliest arrival. Conflicting copies cannot
// silently replace one another merely because their archive filenames sort last.
func uniqueShadowTraffic(events []Event) ([]Event, error) {
	seen := map[string]Event{}
	for _, e := range events {
		if e.Traffic == nil {
			continue
		}
		key := shadowPartKey(e)
		if old, ok := seen[key]; ok {
			if shadowEventFingerprint(old) != shadowEventFingerprint(e) {
				return nil, fmt.Errorf("conflicting traffic part for runtime %s batch %d part %d", e.Traffic.RuntimeID, e.Traffic.BatchSequence, e.Traffic.PartIndex)
			}
			if !e.ReceivedAt.Before(old.ReceivedAt) {
				continue
			}
		}
		seen[key] = e
	}
	out := make([]Event, 0, len(seen))
	for _, e := range seen {
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].ReceivedAt.Equal(out[j].ReceivedAt) {
			return out[i].ReceivedAt.Before(out[j].ReceivedAt)
		}
		return shadowPartKey(out[i]) < shadowPartKey(out[j])
	})
	return out, nil
}

func crossesShadowGap(start, end time.Time, gaps []Event) bool {
	for _, g := range gaps {
		if !g.At.Before(start) && g.At.Before(end) {
			return true
		}
	}
	return false
}

func currentShadowWithdrawals(events []Event, now, until time.Time) []Event {
	latest := map[string]Event{}
	for _, e := range events {
		if e.Revocation == nil || e.At.After(now) || e.ReceivedAt.After(now) || e.Revocation.At.After(now) || !until.IsZero() && !e.ReceivedAt.Before(until) {
			continue
		}
		id := smartexternal.Identity{RuntimeID: e.RuntimeID, ConfigurationID: e.ConfigurationID, CoreVersion: e.CoreVersion}
		key := digest([]any{revocationKey(id, *e.Revocation), e.Revocation.At})
		old, ok := latest[key]
		if !ok || e.At.After(old.At) || e.At.Equal(old.At) && e.ReceivedAt.Before(old.ReceivedAt) {
			latest[key] = e
		}
	}
	keys := make([]string, 0, len(latest))
	for k := range latest {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]Event, 0, len(keys))
	for _, k := range keys {
		out = append(out, latest[k])
	}
	return out
}

func buildShadowQuality(events, gaps, withdrawals []Event, in shadowInputs, filter Filter, now time.Time) (ShadowQuality, error) {
	out := newShadowQuality(in, now)
	out.ReportSince, out.ReportUntil = filter.Since, filter.Until
	withdrawals = currentShadowWithdrawals(withdrawals, now, filter.Until)
	out.Withdrawals = withdrawals
	batches := map[string][]Event{}
	for _, e := range selectShadowTraffic(events, filter, now) {
		key := digest([]any{e.CoreVersion, e.Traffic.RuntimeID, e.Traffic.BatchSequence})
		batches[key] = append(batches[key], e)
	}
	for _, g := range gaps {
		if !g.ReceivedAt.After(now) && !g.At.After(now) && shadowSourceInRange(g.ReceivedAt, shadowLookback(filter.Since), filter.Until) {
			out.ArchiveGaps = append(out.ArchiveGaps, g)
		}
	}
	sort.Slice(out.ArchiveGaps, func(i, j int) bool {
		if !out.ArchiveGaps[i].At.Equal(out.ArchiveGaps[j].At) {
			return out.ArchiveGaps[i].At.Before(out.ArchiveGaps[j].At)
		}
		return out.ArchiveGaps[i].ID < out.ArchiveGaps[j].ID
	})
	profiles := map[string]*shadowProfile{}
	keys := make([]string, 0, len(batches))
	for key := range batches {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		parts := batches[key]
		if !completeRewardBatch(parts) {
			out.TrafficGaps = append(out.TrafficGaps, TrafficGap{RuntimeID: parts[0].Traffic.RuntimeID, BatchSequence: parts[0].Traffic.BatchSequence, Reason: "incomplete_or_inconsistent_batch", Expected: parts[0].Traffic.PartCount, Observed: uint64(len(parts))})
			continue
		}
		var batchReady time.Time
		for _, e := range parts {
			if e.ReceivedAt.After(batchReady) {
				batchReady = e.ReceivedAt
			}
		}
		for _, e := range parts {
			t := e.Traffic
			service, _ := in.resolver.resolve(e.Destination)
			if !matchesTraffic(e, filter, service) {
				continue
			}
			if e.SourceIP == "" || service == "" || len(t.Chains) == 0 {
				if len(t.Windows) > 0 {
					out.Unattributed++
				}
				continue
			}
			role := in.roles.match(e.Destination)
			scope := DeliveryScope{EndpointID: t.EndpointID, Identity: smartexternal.Identity{RuntimeID: t.RuntimeID, ConfigurationID: t.ConfigurationID, CoreVersion: e.CoreVersion}, SourceIP: e.SourceIP, Service: service, Network: e.Network, AddressFamily: e.AddressFamily, Chains: append([]string(nil), t.Chains...)}
			// Producer window numbers restart with the process. Keep the original
			// route in diagnostics while grouping a verified exit across aliases.
			segment := scope
			if segment.EndpointID != "" {
				segment.ConfigurationID = ""
				segment.Chains = nil
			}
			id := digest([]any{segment, role.Role, role.ScoringRoles, in.roleHash, in.resolver.hash})
			p := profiles[id]
			if p == nil {
				p = &shadowProfile{row: ShadowDelivery{ID: id, DeliveryScope: scope, SourceKind: sourceKind(e.SourceIP), Role: role.Role, Hosts: []HostRoleMatch{}, Curves: []DeliveryCurve{}, Reasons: []string{"candidate_host_role_does_not_establish_demand", "delivery_is_not_available_capacity"}}, windows: map[uint64]*shadowWindow{}, hosts: map[string]HostRoleMatch{}}
				profiles[id] = p
			}
			p.hosts[role.Host] = role
			for _, w := range t.Windows {
				if w.At.After(now) || !filter.Until.IsZero() && !w.At.Before(filter.Until) {
					continue
				}
				v := p.windows[w.Sequence]
				if v == nil {
					v = &shadowWindow{TrafficWindow: w, received: batchReady, producerKnown: true}
					v.Download, v.Upload, v.Connections = 0, 0, 0
					v.FirstFlow, v.LastFlow = 0, 0
					p.windows[w.Sequence] = v
				}
				if !v.Start.Equal(w.Start) || !v.At.Equal(w.At) || v.Duration != w.Duration {
					p.invalid = true
					continue
				}
				v.Download += w.Download
				if w.Download > 0 {
					v.hosts = append(v.hosts, e.Destination)
					if w.FirstFlow == 0 || w.LastFlow < w.FirstFlow {
						v.producerKnown = false
					}
				}
				v.Connections += w.Connections
				if w.Download > 0 && w.FirstFlow > 0 && (v.FirstFlow == 0 || w.FirstFlow < v.FirstFlow) {
					v.FirstFlow = w.FirstFlow
				}
				v.LastFlow = max(v.LastFlow, w.LastFlow)
				v.ids = append(v.ids, e.ID)
				if batchReady.After(v.received) {
					v.received = batchReady
				}
			}
		}
	}
	ids := make([]string, 0, len(profiles))
	for id := range profiles {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		p := profiles[id]
		for _, match := range p.hosts {
			p.row.Hosts = append(p.row.Hosts, match)
		}
		sort.Slice(p.row.Hosts, func(i, j int) bool { return p.row.Hosts[i].Host < p.row.Hosts[j].Host })
		if p.invalid {
			p.row.Reasons = append(p.row.Reasons, "conflicting_scope_window_clocks")
		} else {
			var windows []*shadowWindow
			for _, w := range p.windows {
				windows = append(windows, w)
			}
			sort.Slice(windows, func(i, j int) bool { return windows[i].Sequence < windows[j].Sequence })
			for _, ticks := range []int{1, 5, 10} {
				p.row.Curves = append(p.row.Curves, shadowDeliveryCurve(windows, ticks, filter, now, out.ArchiveGaps, p.row.DeliveryScope, withdrawals))
			}
		}
		out.Delivery = append(out.Delivery, p.row)
	}
	tasks, penalties, err := shadowTasks(in, filter, now)
	out.Tasks, out.Penalties = tasks, penalties
	if err != nil {
		return out, err
	}
	out.CapabilityScoring, err = buildCapabilityScoring(out, in, filter, now)
	for i := range out.Delivery {
		for j := range out.Delivery[i].Curves {
			out.Delivery[i].Curves[j].candidates = nil
		}
	}
	return out, err
}

func shadowDeliveryCurve(windows []*shadowWindow, ticks int, filter Filter, now time.Time, gaps []Event, scope DeliveryScope, withdrawals []Event) DeliveryCurve {
	c := DeliveryCurve{Ticks: ticks, State: "unknown_insufficient_contiguous_windows", IndependenceBasis: "producer_ranges_are_not_application_task_ids"}
	var proofs []DeliveryProof
	for end := ticks; end <= len(windows); end++ {
		span := windows[end-ticks : end]
		last := span[len(span)-1]
		valid := !crossesShadowGap(span[0].Start, last.At, gaps)
		var elapsed time.Duration
		p := DeliveryProof{Start: span[0].Start, At: last.At, Ticks: ticks, CounterBasis: "reported_outer_tracker_payload_deltas_unverified_endpoint", TaskIdentityBasis: "unknown_application_task"}
		producerKnown := true
		for i, w := range span {
			d, err := time.ParseDuration(w.Duration)
			if err != nil || d <= 0 || i > 0 && (span[i-1].Sequence+1 != w.Sequence || !span[i-1].At.Equal(w.Start)) {
				valid = false
				break
			}
			elapsed += d
			p.DownloadBytes += w.Download
			p.EventIDs = append(p.EventIDs, w.ids...)
			if w.received.After(p.ReceivedAt) {
				p.ReceivedAt = w.received
			}
			if w.Download > 0 {
				if p.EvidenceAt.IsZero() {
					p.EvidenceAt = w.At
				}
				if !w.producerKnown || w.FirstFlow == 0 || w.LastFlow < w.FirstFlow {
					producerKnown = false
				}
				if w.FirstFlow > 0 && (p.FirstProducer == 0 || w.FirstFlow < p.FirstProducer) {
					p.FirstProducer = w.FirstFlow
				}
				p.LastProducer = max(p.LastProducer, w.LastFlow)
				p.Hosts = append(p.Hosts, w.hosts...)
			}
		}
		if !valid {
			continue
		}
		if !producerKnown {
			p.FirstProducer, p.LastProducer = 0, 0
		}
		c.ObservedRollingWindows++
		p.Duration = elapsed.String()
		p.BytesPerSecond = float64(p.DownloadBytes) / elapsed.Seconds()
		p.EventIDs = sortedUnique(p.EventIDs)
		p.Hosts = sortedUnique(p.Hosts)
		p.LookbackOnly = !filter.Since.IsZero() && p.At.Before(filter.Since)
		p.ID = digest([]any{p.Start, p.At, p.Ticks, p.DownloadBytes, p.Duration, p.EventIDs})
		p.FreshnessBasis = "oldest_positive_tick_of_demonstration"
		p.Freshness, p.ExpiresAt = deliveryFreshness(p.EvidenceAt, now)
		p.FreshEligible = p.Freshness.Factor > 0 && p.DownloadBytes > 0
		proof := smartexternal.Entry{EndpointID: scope.EndpointID, SourceIP: scope.SourceIP, Network: scope.Network, AddressFamily: scope.AddressFamily, Chains: scope.Chains, Hosts: p.Hosts, EvidenceStart: p.Start}
		for _, e := range withdrawals {
			if e.Revocation == nil || e.ReceivedAt.After(now) || e.At.After(now) || e.Revocation.At.After(now) || !scope.acceptsWithdrawal(e) || !filter.Until.IsZero() && !e.ReceivedAt.Before(filter.Until) {
				continue
			}
			if smartexternal.Invalidated(proof, *e.Revocation, now) {
				p.FreshEligible = false
				p.WithdrawalIDs = append(p.WithdrawalIDs, e.ID)
			}
		}
		p.WithdrawalIDs = sortedUnique(p.WithdrawalIDs)
		p.FreshMBPerSecond = p.BytesPerSecond / 1e6 * p.Freshness.Factor
		if !p.FreshEligible {
			p.FreshMBPerSecond = 0
		}
		proofs = append(proofs, p)
	}
	if len(proofs) == 0 {
		return c
	}
	c.candidates = proofs
	c.State = "observed_no_fresh_positive_delivery"
	sort.Slice(proofs, func(i, j int) bool {
		if proofs[i].BytesPerSecond != proofs[j].BytesPerSecond {
			return proofs[i].BytesPerSecond > proofs[j].BytesPerSecond
		}
		if !proofs[i].At.Equal(proofs[j].At) {
			return proofs[i].At.After(proofs[j].At)
		}
		return proofs[i].ID < proofs[j].ID
	})
	c.HistoricalBest = &proofs[0]
	for i := range proofs {
		p := &proofs[i]
		if p.FreshMBPerSecond > 0 && (c.FreshBest == nil || p.FreshMBPerSecond > c.FreshBest.FreshMBPerSecond || p.FreshMBPerSecond == c.FreshBest.FreshMBPerSecond && p.At.After(c.FreshBest.At)) {
			c.FreshBest, c.State = p, "fresh_delivery_demonstrated"
		}
		best := c.HistoricalBest
		if c.SecondDisjointProducer == nil && p.DownloadBytes > 0 && best.FirstProducer > 0 && p.FirstProducer > 0 &&
			(best.LastProducer < p.FirstProducer || p.LastProducer < best.FirstProducer) &&
			(!p.At.After(best.Start) || !best.At.After(p.Start)) {
			c.SecondDisjointProducer = p
		}
	}
	return c
}

func (scope DeliveryScope) acceptsWithdrawal(e Event) bool {
	if e.Revocation == nil {
		return false
	}
	if scope.EndpointID != "" || e.Revocation.EndpointID != "" {
		return scope.EndpointID == e.Revocation.EndpointID
	}
	return e.RuntimeID == scope.RuntimeID && e.ConfigurationID == scope.ConfigurationID && e.CoreVersion == scope.CoreVersion
}

func scopeMatchesFilter(s DeliveryScope, host string, f Filter) bool {
	if f.SourceIP != "" && s.SourceIP != f.SourceIP || f.Service != "" && s.Service != f.Service ||
		f.Network != "" && s.Network != f.Network || f.CoreVersion != "" && s.CoreVersion != f.CoreVersion ||
		f.Target != "" && host != f.Target {
		return false
	}
	for _, want := range []string{f.Node, f.Group} {
		if want == "" {
			continue
		}
		found := false
		for _, hop := range s.Chains {
			found = found || strings.EqualFold(hop, want)
		}
		if !found {
			return false
		}
	}
	return true
}
