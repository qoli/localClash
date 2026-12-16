package smartobserve

import (
	"math"
	"slices"
	"sort"
	"time"

	"localclash/internal/smartexternal"
)

type ScoringRole string

const (
	ScoreBandwidth      ScoringRole = "bandwidth_capability"
	ScoreStability      ScoringRole = "communication_stability"
	ScoreResponsiveness ScoringRole = "response_efficiency"
)

var scoringRoles = []ScoringRole{ScoreBandwidth, ScoreStability, ScoreResponsiveness}

func validScoringRole(r ScoringRole) bool { return slices.Contains(scoringRoles, r) }

// No wire representation: this view cannot be passed to the Smart publisher.
type CapabilityScoring struct {
	Model                  string               `json:"model"`
	Mode                   string               `json:"mode"`
	PublishesToSmart       bool                 `json:"publishes_to_smart"`
	Parameters             CapabilityParameters `json:"candidate_parameters"`
	ResponseEvidenceSHA256 string               `json:"response_evidence_sha256,omitempty"`
	ResponseEvidence       []ResponseEvidence   `json:"response_evidence,omitempty"`
	Rows                   []CapabilityScore    `json:"exits"`
	Limitations            []string             `json:"limitations"`
}

type CapabilityParameters struct {
	Status                   string                  `json:"status"`
	BandwidthFloorMBPS       float64                 `json:"bandwidth_floor_mb_per_second"`
	BandwidthCeilingMBPS     float64                 `json:"bandwidth_ceiling_mb_per_second"`
	MinimumBytes             int64                   `json:"minimum_received_bytes"`
	SingleDeliveryConfidence float64                 `json:"single_delivery_confidence"`
	RoleCaps                 map[ScoringRole]float64 `json:"role_caps"`
	StabilityIntervals       int                     `json:"stability_required_intervals"`
	StabilityInterval        string                  `json:"stability_interval"`
	ResponseRequests         int                     `json:"response_required_comparable_requests"`
	HalfLife                 string                  `json:"half_life"`
	Expiry                   string                  `json:"expiry"`
	ClockTolerance           string                  `json:"clock_tolerance"`
}

type CapabilityScore struct {
	EndpointID string `json:"endpoint_id,omitempty"`
	ID         string `json:"id"`
	smartexternal.Identity
	Network                string                `json:"network"`
	Chains                 []string              `json:"chains"`
	ProxyEligible          bool                  `json:"proxy_eligible"`
	ObservedJudges         []CapabilityJudge     `json:"observed_judges"`
	Roles                  []CapabilityRoleScore `json:"roles"`
	Evidence               []CapabilityProof     `json:"evidence"`
	EvidenceConsidered     int                   `json:"evidence_candidates_considered"`
	PositivePoints         float64               `json:"positive_points"`
	NegativePoints         float64               `json:"negative_points"`
	NetPoints              float64               `json:"net_points"`
	HypotheticalMultiplier float64               `json:"hypothetical_multiplier"`
}

type CapabilityJudge struct {
	Scope DeliveryScope   `json:"evidence_scope"`
	Hosts []HostRoleMatch `json:"host_roles"`
}

type CapabilityRoleScore struct {
	Role                ScoringRole `json:"role"`
	State               string      `json:"state"`
	PositivePoints      float64     `json:"positive_points"`
	NegativePoints      float64     `json:"negative_points"`
	SelectedEvidenceIDs []string    `json:"selected_evidence_ids"`
	Reasons             []string    `json:"reasons"`
}

type CapabilityProof struct {
	ID             string          `json:"id"`
	Role           ScoringRole     `json:"scoring_role"`
	Kind           string          `json:"kind"`
	State          string          `json:"state"`
	Scope          DeliveryScope   `json:"evidence_scope"`
	Hosts          []string        `json:"evidence_hosts"`
	Start          time.Time       `json:"start"`
	EvidenceAt     time.Time       `json:"evidence_at,omitzero"`
	ReceivedAt     time.Time       `json:"received_at"`
	Duration       string          `json:"measured_duration,omitempty"`
	DownloadBytes  int64           `json:"download_bytes,omitempty"`
	BytesPerSecond float64         `json:"normalized_bytes_per_second,omitempty"`
	Confidence     float64         `json:"confidence"`
	RawPoints      float64         `json:"raw_points"` // signed, 0..100 scale, not wire fractions
	Points         float64         `json:"points_as_of"`
	Freshness      RewardFreshness `json:"freshness"`
	ExpiresAt      time.Time       `json:"expires_at,omitzero"`
	EventIDs       []string        `json:"event_ids"`
	TaskIDs        []string        `json:"task_ids,omitempty"`
	FaultID        string          `json:"fault_id,omitempty"`
	FailureScope   string          `json:"failure_scope,omitempty"`
	InvalidatedBy  []string        `json:"invalidated_by,omitempty"`
	Reasons        []string        `json:"reasons"`
}

func newCapabilityScoring(in shadowInputs) CapabilityScoring {
	return CapabilityScoring{Model: "capability_roles_v1", Mode: "offline_shadow_only", Rows: []CapabilityScore{}, ResponseEvidenceSHA256: in.responseHash,
		Parameters: CapabilityParameters{Status: "provisional_uncalibrated", BandwidthFloorMBPS: 1, BandwidthCeilingMBPS: 20,
			MinimumBytes: 1_000_000, SingleDeliveryConfidence: .5, RoleCaps: map[ScoringRole]float64{ScoreBandwidth: 60, ScoreStability: 10, ScoreResponsiveness: 5},
			StabilityIntervals: 3, StabilityInterval: "30s", ResponseRequests: 2, HalfLife: smartexternal.HalfLife.String(), Expiry: smartexternal.Lifetime.String(), ClockTolerance: "max(1ms,0.1% measured duration)"},
		Limitations: []string{
			"candidate points are provisional; max positive minus max qualified negative, clamped to native baseline, never published",
			"host, source, service and family are evidence provenance, not consumer eligibility; exact runtime/configuration/network/ordered chain are kept",
			"tracker delivery is observed payload, not verified content or available path capacity; disjoint producers are not independent application tasks",
			"response correctness, expected replies, path attribution and healthy network timing require referenced external evidence; counters and connection age cannot supply them",
			"failure attribution limited to a host on a path invalidates that evidence only; it does not declare the whole exit unhealthy",
			"DIRECT and router loopback evidence cannot reward a proxy; native candidate eligibility and winner outcomes are not simulated",
			"negative values exist only in this table; the current Smart API can remove rewards but cannot reduce the native baseline",
		}}
}

func capabilityExitID(id smartexternal.Identity, network string, chains []string, endpoint string) string {
	if endpoint != "" {
		return digest([]any{"endpoint-v1", endpoint, network})
	}
	return digest([]any{id, network, chains})
}

func bandwidthPoints(rate, confidence float64) float64 {
	if rate <= 1e6 {
		return 0
	}
	return 60 * min(1, math.Log(rate/1e6)/math.Log(20)) * confidence
}

func finishCapabilityProof(p *CapabilityProof, now time.Time) {
	if p.RawPoints < 0 && p.FailureScope == "host_on_path" {
		p.Reasons = append(p.Reasons, "host_limited_negative_withdraws_matching_proof_only_not_exit_wide_deduction")
	}
	p.Freshness, p.ExpiresAt = deliveryFreshness(p.EvidenceAt, now)
	p.Points = p.RawPoints * p.Freshness.Factor
	if len(p.InvalidatedBy) > 0 {
		p.Points, p.State = 0, "invalidated_requires_new_evidence"
	} else if p.RawPoints != 0 && p.Freshness.Factor == 0 {
		p.State = "expired"
	}
	if p.State == "" {
		p.State = "qualified"
	}
	p.EventIDs, p.TaskIDs, p.Reasons = sortedUnique(p.EventIDs), sortedUnique(p.TaskIDs), sortedUnique(p.Reasons)
	if p.ID == "" {
		p.ID = digest([]any{p.Role, p.Kind, p.Scope, p.Start, p.EvidenceAt, p.EventIDs, p.TaskIDs})
	}
}

func buildCapabilityScoring(q ShadowQuality, in shadowInputs, f Filter, now time.Time) (CapabilityScoring, error) {
	out := newCapabilityScoring(in)
	groups := map[string]*CapabilityScore{}
	rowFor := func(s DeliveryScope) *CapabilityScore {
		id := capabilityExitID(s.Identity, s.Network, s.Chains, s.EndpointID)
		if groups[id] == nil {
			groups[id] = &CapabilityScore{ID: id, EndpointID: s.EndpointID, Identity: s.Identity, Network: s.Network, Chains: s.Chains,
				ProxyEligible: len(s.Chains) >= 2 && !slices.Contains(s.Chains, "DIRECT") && !slices.Contains(s.Chains, "REJECT"), Evidence: []CapabilityProof{}}
		}
		return groups[id]
	}
	add := func(p CapabilityProof) { rowFor(p.Scope).Evidence = append(rowFor(p.Scope).Evidence, p) }
	for _, d := range q.Delivery {
		row := rowFor(d.DeliveryScope)
		row.ObservedJudges = append(row.ObservedJudges, CapabilityJudge{Scope: d.DeliveryScope, Hosts: d.Hosts})
		for _, c := range d.Curves {
			for _, p := range c.candidates {
				eligible := len(p.Hosts) > 0
				for _, host := range p.Hosts {
					eligible = eligible && slices.Contains(in.roles.match(host).ScoringRoles, ScoreBandwidth)
				}
				if !eligible {
					continue
				}
				duration, _ := time.ParseDuration(p.Duration)
				wallDuration := p.At.Sub(p.Start)
				// Duration may use Go's monotonic clock while serialized timestamps
				// retain wall time. Small clock slew is not a lost producer tick.
				clockDelta := duration - wallDuration
				if clockDelta < 0 {
					clockDelta = -clockDelta
				}
				normalized := max(duration, wallDuration, time.Duration(p.Ticks)*time.Second)
				proof := CapabilityProof{ID: digest([]string{"bandwidth", d.ID, p.ID}), Role: ScoreBandwidth, Kind: "aligned_payload_delivery", Scope: d.DeliveryScope,
					Hosts: p.Hosts, Start: p.Start, EvidenceAt: p.EvidenceAt, ReceivedAt: p.ReceivedAt, Duration: p.Duration,
					DownloadBytes: p.DownloadBytes, BytesPerSecond: float64(p.DownloadBytes) / normalized.Seconds(), Confidence: .5, EventIDs: p.EventIDs,
					InvalidatedBy: p.WithdrawalIDs, Reasons: []string{"reported_payload_not_verified_content", "overlapping_windows_not_independent_tasks", "freshness_from_oldest_positive_tick"}}
				if duration <= 0 || wallDuration <= 0 || clockDelta > max(time.Millisecond, duration/1000) {
					proof.State, proof.Reasons = "unknown_inconsistent_window_clock", append(proof.Reasons, "duration_does_not_match_source_window_clocks")
				} else if p.DownloadBytes < out.Parameters.MinimumBytes {
					proof.State, proof.Reasons = "insufficient_volume", append(proof.Reasons, "below_minimum_received_bytes")
				} else {
					proof.RawPoints = bandwidthPoints(proof.BytesPerSecond, .5)
					if proof.RawPoints == 0 {
						proof.State, proof.Reasons = "below_absolute_speed_floor", append(proof.Reasons, "relative_advantage_alone_is_not_high_bandwidth")
					}
				}
				if time.Duration(p.Ticks)*time.Second > max(duration, wallDuration) {
					proof.Reasons = append(proof.Reasons, "short_tail_rate_normalized_to_one_second_per_tick")
				}
				if clockDelta > 0 && clockDelta <= max(time.Millisecond, duration/1000) {
					proof.Reasons = append(proof.Reasons, "small_monotonic_wall_clock_difference_tolerated")
				}
				add(proof)
			}
		}
	}
	for _, t := range q.Tasks {
		d := t.Evidence
		if !slices.Contains(t.Role.ScoringRoles, ScoreBandwidth) {
			continue
		}
		p := CapabilityProof{ID: digest([]string{"task-score", t.ID}), Role: ScoreBandwidth, Kind: "verified_content_task", Scope: d.Scope, Hosts: []string{d.Host},
			Start: d.StartedAt, EvidenceAt: t.EvidenceAt, ReceivedAt: d.ReceivedAt, EventIDs: []string{}, TaskIDs: []string{t.ID}, Reasons: append([]string{}, t.Reasons...)}
		if !t.PathAttributionConfirmed {
			p.State = "unknown_path_attribution"
		} else if t.ShadowPenaltyFraction != nil && *t.ShadowPenaltyFraction < 0 {
			p.RawPoints, p.FaultID, p.FailureScope = 60**t.ShadowPenaltyFraction, t.ID, "host_on_path"
			p.Reasons = append(p.Reasons, "confirmed_pending_content_deadline_shortfall")
		} else if t.State == "target_met_by_deadline" && d.CompletedAt != nil && d.FinalContentBytes != nil && *d.FinalContentBytes >= out.Parameters.MinimumBytes && hasDemandBasis(d.ProgressBasis, "application_content", "endpoint_content", "verified_content") {
			p.EvidenceAt = d.StartedAt // conservative: no per-content delivery clock was supplied
			p.Duration = d.CompletedAt.Sub(d.StartedAt).String()
			p.DownloadBytes, p.Confidence = *d.FinalContentBytes, .5
			p.BytesPerSecond = float64(p.DownloadBytes) / max(time.Second, d.CompletedAt.Sub(d.StartedAt)).Seconds()
			p.RawPoints = bandwidthPoints(p.BytesPerSecond, p.Confidence)
			p.Reasons = append(p.Reasons, "deduplicated_content_delivery_with_task_identity", "freshness_from_task_start_no_finer_delivery_clock")
		} else {
			p.State, p.Reasons = "unknown_or_insufficient_demand", append(p.Reasons, "small_or_unverified_task_is_not_a_failure")
		}
		add(p)
	}
	responses, err := visibleResponses(in.responses, f, now)
	if err != nil {
		return out, err
	}
	out.ResponseEvidence = responses
	for _, p := range scoreResponseEvidence(responses, in.roles, now) {
		add(p)
	}
	for _, r := range groups {
		// Two independently identified content tasks can strengthen confidence.
		// Producer IDs and overlapping sampling scales alone never do this.
		original := append([]CapabilityProof{}, r.Evidence...)
		for i, a := range original {
			if a.Kind != "verified_content_task" || a.RawPoints <= 0 {
				continue
			}
			for _, b := range original[i+1:] {
				if b.Kind != a.Kind || b.RawPoints <= 0 || !sameEvidencePath(a.Scope, b.Scope) || a.TaskIDs[0] == b.TaskIDs[0] {
					continue
				}
				p := a
				p.ID, p.Kind, p.Confidence = digest([]string{a.ID, b.ID}), "two_independent_content_tasks", 1
				p.Start, p.EvidenceAt, p.ReceivedAt = minTime(a.Start, b.Start), minTime(a.EvidenceAt, b.EvidenceAt), maxTime(a.ReceivedAt, b.ReceivedAt)
				p.Hosts, p.TaskIDs = sortedUnique(append(append([]string{}, a.Hosts...), b.Hosts...)), append([]string{a.TaskIDs[0]}, b.TaskIDs[0])
				p.BytesPerSecond, p.DownloadBytes = min(a.BytesPerSecond, b.BytesPerSecond), min(a.DownloadBytes, b.DownloadBytes)
				p.RawPoints = bandwidthPoints(p.BytesPerSecond, 1)
				p.Reasons = []string{"two_distinct_verified_content_tasks", "conservative_lower_rate_and_oldest_evidence_clock"}
				r.Evidence = append(r.Evidence, p)
			}
		}
		for i := range r.Evidence {
			p := &r.Evidence[i]
			if p.RawPoints > 0 {
				for _, failure := range original {
					if failure.RawPoints >= 0 || p.Start.After(failure.EvidenceAt) || sourceKind(failure.Scope.SourceIP) == "router_loopback" {
						continue
					}
					if failure.FailureScope == "exit_confirmed" || sameEvidencePath(failure.Scope, p.Scope) && intersectsHosts(p.Hosts, failure.Hosts) {
						p.InvalidatedBy = append(p.InvalidatedBy, failure.ID)
					}
				}
				for _, e := range q.Withdrawals {
					if e.IdentityMatches(p.Scope.Identity) && smartexternal.Invalidated(smartexternal.Entry{SourceIP: p.Scope.SourceIP, Network: p.Scope.Network, AddressFamily: p.Scope.AddressFamily, Chains: p.Scope.Chains, Hosts: p.Hosts, EvidenceStart: p.Start}, *e.Revocation, now) {
						p.InvalidatedBy = append(p.InvalidatedBy, e.ID)
					}
				}
			}
			p.InvalidatedBy = sortedUnique(p.InvalidatedBy)
			if sourceKind(p.Scope.SourceIP) == "router_loopback" || !r.ProxyEligible {
				p.RawPoints, p.State = 0, "ineligible_proxy_evidence"
				p.Reasons = append(p.Reasons, "direct_reject_or_loopback_cannot_reward_proxy")
			}
			finishCapabilityProof(p, now)
		}
		sort.Slice(r.Evidence, func(i, j int) bool { return r.Evidence[i].ID < r.Evidence[j].ID })
		for _, role := range scoringRoles {
			v := CapabilityRoleScore{Role: role, State: "unknown_missing_qualified_evidence", SelectedEvidenceIDs: []string{}, Reasons: []string{}}
			hasProof, hasJudge := false, false
			for _, judge := range r.ObservedJudges {
				for _, host := range judge.Hosts {
					hasJudge = hasJudge || slices.Contains(host.ScoringRoles, role)
				}
			}
			for _, p := range r.Evidence {
				if p.Role != role {
					continue
				}
				hasProof = true
				if p.Points > v.PositivePoints {
					v.PositivePoints = p.Points
				}
				if -p.Points > v.NegativePoints {
					v.NegativePoints = -p.Points
				}
				v.Reasons = append(v.Reasons, p.Reasons...)
			}
			wantPositive, wantNegative := true, true
			for _, p := range r.Evidence {
				if p.Role == role && (wantPositive && p.Points > 0 && p.Points == v.PositivePoints || wantNegative && p.Points < 0 && -p.Points == v.NegativePoints) {
					v.SelectedEvidenceIDs = append(v.SelectedEvidenceIDs, p.ID)
					if p.Points > 0 {
						wantPositive = false
					} else {
						wantNegative = false
					}
				}
			}
			if v.PositivePoints > 0 || v.NegativePoints > 0 {
				v.State = "qualified_evidence"
			} else {
				v.Reasons = append(v.Reasons, "no_fresh_qualified_proof_is_not_failure_or_success")
				if !hasProof {
					if !hasJudge {
						v.Reasons = append(v.Reasons, "no_observed_host_qualified_for_scoring_role")
					} else if role == ScoreBandwidth {
						v.Reasons = append(v.Reasons, "missing_qualified_delivery_windows_or_verified_content")
					} else {
						v.Reasons = append(v.Reasons, "missing_matched_expected_response_evidence")
					}
				}
			}
			v.Reasons = sortedUnique(v.Reasons)
			r.Roles = append(r.Roles, v)
			r.PositivePoints = max(r.PositivePoints, v.PositivePoints)
		}
		// A host-limited deficit is kept as a signed role assessment and has
		// already withdrawn matching proofs. It cannot deduct from unrelated
		// healthy hosts without evidence attributing the failure to the exit.
		for _, p := range r.Evidence {
			if p.FailureScope == "exit_confirmed" {
				r.NegativePoints = max(r.NegativePoints, -p.Points)
			}
		}
		r.NetPoints = max(0, r.PositivePoints-r.NegativePoints)
		r.HypotheticalMultiplier = 1 + r.NetPoints/100
		r.EvidenceConsidered = len(r.Evidence)
		r.Evidence = representativeCapabilityProofs(r.Evidence, r.Roles)
		out.Rows = append(out.Rows, *r)
	}
	sort.Slice(out.Rows, func(i, j int) bool { return out.Rows[i].ID < out.Rows[j].ID })
	return out, nil
}

// Keep the strongest current and historical proof of each state/kind/scope in
// the query view. Repeated rolling windows remain reproducible from their event
// IDs, not a growing second copy of every raw sample in every replay frame.
func representativeCapabilityProofs(proofs []CapabilityProof, roles []CapabilityRoleScore) []CapabilityProof {
	best := map[string]CapabilityProof{}
	selected := map[string]bool{}
	for _, role := range roles {
		for _, id := range role.SelectedEvidenceIDs {
			selected[id] = true
		}
	}
	for _, p := range proofs {
		if selected[p.ID] {
			best[p.ID] = p
		}
		key := digest([]any{p.Role, p.Kind, p.State, p.Scope, p.Hosts, p.RawPoints < 0})
		old, ok := best[key]
		if !ok || math.Abs(p.Points) > math.Abs(old.Points) || math.Abs(p.Points) == math.Abs(old.Points) && (math.Abs(p.RawPoints) > math.Abs(old.RawPoints) || math.Abs(p.RawPoints) == math.Abs(old.RawPoints) && p.EvidenceAt.After(old.EvidenceAt)) {
			best[key] = p
		}
	}
	out := make([]CapabilityProof, 0, len(best))
	seen := map[string]bool{}
	for _, p := range best {
		if !seen[p.ID] {
			out = append(out, p)
			seen[p.ID] = true
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func sameEvidencePath(a, b DeliveryScope) bool {
	return a.SourceIP == b.SourceIP && a.AddressFamily == b.AddressFamily && sameDeliveryExit(a, b)
}

func sameDeliveryExit(a, b DeliveryScope) bool {
	if a.Network != b.Network {
		return false
	}
	if a.EndpointID != "" || b.EndpointID != "" {
		return a.EndpointID == b.EndpointID
	}
	return a.Identity == b.Identity && slices.Equal(a.Chains, b.Chains)
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}
func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}
func intersectsHosts(a, b []string) bool {
	for _, h := range a {
		if slices.Contains(b, h) {
			return true
		}
	}
	return false
}

func (e Event) IdentityMatches(id smartexternal.Identity) bool {
	return e.RuntimeID == id.RuntimeID && e.ConfigurationID == id.ConfigurationID && e.CoreVersion == id.CoreVersion
}
