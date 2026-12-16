package smartobserve

import (
	"math"
	"slices"
	"sort"
	"time"

	"localclash/internal/logarchive"
	"localclash/internal/smartexternal"
)

const (
	bandwidthHistoryLifetime  = 2 * time.Hour
	bandwidthHistoryWeight    = 0.25
	capabilityReplayModel     = "capability_roles_v1"
	bandwidthTieredDecayModel = "bandwidth_tiered_decay_v1"
)

var bandwidthReplayThresholds = [...]float64{0, .005, .01, .02}
var bandwidthTieredHalfLives = map[int]time.Duration{
	1:  smartexternal.HalfLife,
	5:  150 * time.Second,
	10: 3 * time.Minute,
}
var bandwidthHistoryModels = [...]struct {
	name     string
	halfLife time.Duration
}{
	{"bandwidth_history_15m", 15 * time.Minute},
	{"bandwidth_history_30m", 30 * time.Minute},
	{"bandwidth_history_60m", time.Hour},
}

type BandwidthReplayComparison struct {
	Basis                             string                  `json:"basis"`
	HistoryLifetime                   string                  `json:"history_lifetime"`
	HistoryWeight                     float64                 `json:"historical_absolute_score_weight"`
	Clocks                            int                     `json:"receipt_clocks"`
	ExitObservations                  int                     `json:"exit_clock_observations"`
	BandwidthPositiveWithoutDecision  int                     `json:"positive_bandwidth_observations_without_recorded_relative_decision"`
	StrongestBandwidthWithoutDecision *BandwidthReplayExample `json:"strongest_bandwidth_without_recorded_relative_decision"`
	Models                            []BandwidthReplayModel  `json:"models"`
	Last                              BandwidthReplayFrame    `json:"last"`
	Frames                            []BandwidthReplayFrame  `json:"frames,omitempty"`
	CandidateWinnerChanges            *int                    `json:"candidate_winner_changes"`
	Limitations                       []string                `json:"limitations"`
}

type BandwidthReplayModel struct {
	Model                 string                       `json:"model"`
	HalfLife              string                       `json:"half_life,omitempty"`
	HalfLifeByTicks       map[int]string               `json:"half_life_by_ticks,omitempty"`
	Missing               int                          `json:"missing"`
	Neutral               int                          `json:"zero"`
	Positive              int                          `json:"positive"`
	Thresholds            []BandwidthReplayThreshold   `json:"publication_thresholds"`
	RelativeBonusCoverage *BandwidthReplayPeerCoverage `json:"relative_bonus_coverage,omitempty"`
}

type BandwidthReplayPeerCoverage struct {
	FreshProofObservations            int `json:"fresh_proof_clock_observations"`
	WithAlternateExit                 int `json:"with_alternate_exit_in_scope_and_tier"`
	WithComparablePeer                int `json:"with_comparable_peer"`
	WithRelativeBonus                 int `json:"with_positive_net_bonus"`
	ExitObservationsWithRelativeBonus int `json:"positive_exit_clock_observations_with_bonus"`
}

type BandwidthReplayThreshold struct {
	MinimumPoints  float64 `json:"minimum_points"`
	Eligible       int     `json:"positive_observations_eligible"`
	BelowThreshold int     `json:"positive_observations_below_threshold"`
}

type BandwidthReplayFrame struct {
	At   time.Time            `json:"at"`
	Rows []BandwidthReplayRow `json:"exits"`
}

type BandwidthReplayRow struct {
	EndpointID string `json:"endpoint_id,omitempty"`
	ExitID     string `json:"exit_id"`
	smartexternal.Identity
	Network                  string                           `json:"network"`
	Chains                   []string                         `json:"chains"`
	RecordedRelativeDecision bool                             `json:"recorded_relative_decision_in_report"`
	Scores                   map[string]*BandwidthReplayScore `json:"scores"`
}

type BandwidthReplayScore struct {
	Points     float64                  `json:"points_0_to_1"`
	Historical bool                     `json:"historical,omitempty"`
	Scope      *DeliveryScope           `json:"evidence_scope,omitempty"`
	Evidence   *BandwidthReplayEvidence `json:"evidence,omitempty"`
}

type BandwidthReplayEvidence struct {
	Qualification         string               `json:"qualification,omitempty"`
	ID                    string               `json:"id"`
	Start                 time.Time            `json:"start"`
	At                    time.Time            `json:"at"`
	SourceClock           time.Time            `json:"source_evidence_at"`
	ReceivedAt            time.Time            `json:"received_at"`
	ScoreClock            time.Time            `json:"score_evidence_at"`
	Hosts                 []string             `json:"hosts"`
	EventIDs              []string             `json:"event_ids"`
	Ticks                 int                  `json:"ticks"`
	DownloadBytes         int64                `json:"download_bytes"`
	BytesPerSecond        float64              `json:"bytes_per_second"`
	ScoringBytesPerSecond float64              `json:"scoring_bytes_per_second"`
	RawPoints             float64              `json:"raw_points"`
	RelativeBonus         float64              `json:"relative_bonus,omitempty"`
	Peer                  *BandwidthReplayPeer `json:"peer,omitempty"`
}

type BandwidthReplayPeer struct {
	ID                    string        `json:"id"`
	Scope                 DeliveryScope `json:"evidence_scope"`
	SourceClock           time.Time     `json:"source_evidence_at"`
	ScoringBytesPerSecond float64       `json:"scoring_bytes_per_second"`
}

type BandwidthReplayExample struct {
	At time.Time `json:"at"`
	BandwidthReplayRow
}

type replayBatch struct {
	key, runtime, core string
	parts              []Event
	ready, first, last time.Time
	firstSeq, lastSeq  uint64
}

// Readiness is the causal cut for a complete batch, independent of how long
// any candidate is scored. Source windows at the report boundary stay excluded.
func replayBandwidthBatches(events []Event, until time.Time) []replayBatch {
	grouped := map[string][]Event{}
	for _, event := range events {
		key := shadowBatchKey(event)
		grouped[key] = append(grouped[key], event)
	}
	out := make([]replayBatch, 0, len(grouped))
	for key, parts := range grouped {
		if !completeRewardBatch(parts) {
			continue
		}
		batch := replayBatch{key: key, runtime: parts[0].Traffic.RuntimeID, core: parts[0].CoreVersion, parts: parts}
		for i, event := range parts {
			batch.ready = maxTime(batch.ready, maxTime(event.At, event.ReceivedAt))
			for j, w := range event.Traffic.Windows {
				if !w.At.Before(until) {
					traffic := *event.Traffic
					traffic.Windows = traffic.Windows[:j]
					parts[i].Traffic = &traffic
					break
				}
				if batch.first.IsZero() || w.At.Before(batch.first) {
					batch.first = w.At
				}
				batch.last = maxTime(batch.last, w.At)
				if batch.firstSeq == 0 || w.Sequence < batch.firstSeq {
					batch.firstSeq = w.Sequence
				}
				batch.lastSeq = max(batch.lastSeq, w.Sequence)
			}
		}
		if !batch.last.IsZero() {
			out = append(out, batch)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].ready.Equal(out[j].ready) {
			return out[i].key < out[j].key
		}
		return out[i].ready.Before(out[j].ready)
	})
	return out
}

type bandwidthReplay struct {
	report          BandwidthReplayComparison
	includeFrames   bool
	pending, active []replayBatch
	gaps            []Event
	withdrawals     []Event
	recorded        map[string]bool
	history         map[string]*bandwidthProofHistory
	failures        map[string]CapabilityProof
}

func newBandwidthReplay(events, gaps, withdrawals []Event, decisions []ReplayRow, f Filter, includeFrames bool) bandwidthReplay {
	r := bandwidthReplay{
		includeFrames: includeFrames, pending: replayBandwidthBatches(events, f.Until), gaps: gaps, withdrawals: withdrawals,
		recorded: map[string]bool{}, history: map[string]*bandwidthProofHistory{}, failures: map[string]CapabilityProof{},
		report: BandwidthReplayComparison{
			Basis:           "common_30s_receipt_clocks_by_runtime_configuration_core_protocol_and_ordered_chain",
			HistoryLifetime: bandwidthHistoryLifetime.String(), HistoryWeight: bandwidthHistoryWeight,
			Limitations: []string{
				"each score is the maximum eligible score for the same exit at the given clock after the report filters; null means missing and zero is a neutral observation",
				"threshold counts cover positive exit-clock observations at or above the minimum; they do not count controller updates or requests",
				"the relative model is recomputed from available traffic; archived relative decisions are an independent coverage reference for the report interval",
				"the tiered decay model uses the same demonstrations, peer matching and five-minute expiry as the fresh bandwidth model. Each proof retains its original evidence clock",
				"relative bonus coverage counts fresh demonstrations matching the report filter at each clock, including proofs below the publication threshold",
				"historical variants take the larger of the fresh bandwidth score and the decayed absolute proof; relative bonuses expire on their fresh clock",
				"the archive does not establish native winner changes or application outcomes",
			},
		},
	}
	addModel := func(model BandwidthReplayModel) {
		for _, minimum := range bandwidthReplayThresholds {
			model.Thresholds = append(model.Thresholds, BandwidthReplayThreshold{MinimumPoints: minimum})
		}
		r.report.Models = append(r.report.Models, model)
	}
	addModel(BandwidthReplayModel{Model: smartexternal.RelativeModel, HalfLife: smartexternal.HalfLife.String()})
	addModel(BandwidthReplayModel{Model: capabilityReplayModel, HalfLife: smartexternal.HalfLife.String()})
	addModel(BandwidthReplayModel{Model: bandwidthModel, HalfLife: smartexternal.HalfLife.String(), RelativeBonusCoverage: &BandwidthReplayPeerCoverage{}})
	tiered := BandwidthReplayModel{
		Model: bandwidthTieredDecayModel, HalfLifeByTicks: map[int]string{},
		RelativeBonusCoverage: &BandwidthReplayPeerCoverage{},
	}
	for ticks, halfLife := range bandwidthTieredHalfLives {
		tiered.HalfLifeByTicks[ticks] = halfLife.String()
	}
	addModel(tiered)
	for _, model := range bandwidthHistoryModels {
		addModel(BandwidthReplayModel{Model: model.name, HalfLife: model.halfLife.String()})
	}
	for _, row := range decisions {
		if !row.LookbackOnly && row.ScoringModel != bandwidthModel && (row.Snapshot == nil || row.Snapshot.ScoringModel == "" || row.Snapshot.ScoringModel == smartexternal.RelativeModel) {
			for _, host := range row.Hosts {
				if scopeMatchesFilter(DeliveryScope{EndpointID: row.EndpointID, Identity: row.Identity, SourceIP: row.SourceIP, Service: row.Service, Network: row.Network, AddressFamily: row.AddressFamily, Chains: row.Chains}, host, f) {
					r.recorded[capabilityExitID(row.Identity, row.Network, row.Chains, row.EndpointID)] = true
				}
			}
		}
	}
	return r
}

// Only the recent input is scored on ordinary clocks. The first clock seeds
// history from the copy. Delayed batches can also supply proof using their
// adjacent producer ticks, without rescoring unrelated old traffic.
func (r *bandwidthReplay) inputs(now time.Time) (recent, candidates map[string][]Event) {
	freshCutoff := now.Add(-smartexternal.Lifetime - logarchive.SweepInterval)
	historyCutoff := now.Add(-bandwidthHistoryLifetime - logarchive.SweepInterval)
	seedHistory := r.report.Clocks == 0
	var delayed []replayBatch
	for len(r.pending) > 0 && !r.pending[0].ready.After(now) {
		batch := r.pending[0]
		r.pending[0] = replayBatch{}
		r.pending = r.pending[1:]
		if batch.last.Before(historyCutoff) {
			continue
		}
		r.active = append(r.active, batch)
		if !seedHistory && batch.first.Before(freshCutoff) {
			delayed = append(delayed, batch)
		}
	}
	recent = map[string][]Event{}
	candidates = map[string][]Event{}
	kept := r.active[:0]
	for _, batch := range r.active {
		if batch.last.Before(historyCutoff) {
			continue
		}
		kept = append(kept, batch)
		if !batch.last.Before(freshCutoff) {
			recent[batch.key] = batch.parts
			candidates[batch.key] = batch.parts
		} else if seedHistory || slices.ContainsFunc(delayed, batch.adjacent) {
			candidates[batch.key] = batch.parts
		}
	}
	clear(r.active[len(kept):])
	r.active = kept
	return recent, candidates
}

func (b replayBatch) adjacent(other replayBatch) bool {
	if b.runtime != other.runtime || b.core != other.core {
		return false
	}
	maxSpanGap := uint64(bandwidthScales[len(bandwidthScales)-1].ticks - 1)
	return (b.firstSeq <= other.lastSeq || b.firstSeq-other.lastSeq <= maxSpanGap) &&
		(other.firstSeq <= b.lastSeq || other.firstSeq-b.lastSeq <= maxSpanGap)
}

func (r *bandwidthReplay) addFrame(frame ShadowQuality, in shadowInputs, f Filter) {
	now := frame.AsOf
	recent, candidateInputs := r.inputs(now)
	withdrawals := currentShadowWithdrawals(r.withdrawals, now, f.Until)
	allRevocations := map[smartexternal.Identity][]smartexternal.Revocation{}
	freshRevocations := map[smartexternal.Identity][]smartexternal.Revocation{}
	for _, event := range withdrawals {
		rev := *event.Revocation
		id := smartexternal.Identity{RuntimeID: event.RuntimeID, ConfigurationID: event.ConfigurationID, CoreVersion: event.CoreVersion}
		if !rev.At.Before(now.Add(-bandwidthHistoryLifetime-logarchive.SweepInterval)) || now.Before(rev.Until) {
			allRevocations[id] = append(allRevocations[id], rev)
		}
		if !rev.At.Before(now.Add(-smartexternal.Lifetime)) {
			freshRevocations[id] = append(freshRevocations[id], rev)
		}
	}

	revokedFor := indexRevocations(allRevocations)
	rows := map[string]*BandwidthReplayRow{}
	rowFor := func(id smartexternal.Identity, network string, chains []string, endpoint string) *BandwidthReplayRow {
		if endpoint != "" {
			r.report.Basis = "common_30s_receipt_clocks_by_verified_endpoint_and_protocol_or_legacy_chain"
		}
		key := capabilityExitID(id, network, chains, endpoint)
		if rows[key] == nil {
			row := BandwidthReplayRow{ExitID: key, EndpointID: endpoint, Identity: id, Network: network, Chains: chains,
				RecordedRelativeDecision: r.recorded[key], Scores: map[string]*BandwidthReplayScore{}}
			for _, model := range r.report.Models {
				row.Scores[model.Model] = nil
			}
			rows[key] = &row
		}
		return rows[key]
	}
	advice := buildAdvice(recent, in.resolver, now, freshRevocations)
	for _, old := range advice.RelativeRows {
		if len(old.Chains) < 2 || old.Eligibility != "eligible" && old.Eligibility != "needs_comparison" && old.Eligibility != "awaiting_revalidation" {
			continue
		}
		scope := DeliveryScope{EndpointID: old.EndpointID, Identity: old.Identity, SourceIP: old.SourceIP, Service: old.Service, Network: old.Network, AddressFamily: old.AddressFamily, Chains: old.Chains}
		if scopeMatchesFilter(scope, old.Hosts[0], f) {
			rowFor(old.Identity, old.Network, old.Chains, old.EndpointID).set(smartexternal.RelativeModel, BandwidthReplayScore{Points: old.Points})
		}
	}
	for _, score := range frame.CapabilityScoring.Rows {
		if score.ProxyEligible {
			rowFor(score.Identity, score.Network, score.Chains, score.EndpointID).set(capabilityReplayModel, BandwidthReplayScore{Points: score.NetPoints / 100})
		}
	}
	// Candidate absence alone cannot distinguish a neutral observation from a
	// missing batch, unmapped host or ineligible path.
	for _, parts := range recent {
		for _, e := range parts {
			service, _ := in.resolver.resolve(e.Destination)
			if !validBandwidthScope(e, service) || !slices.Contains(in.roles.match(e.Destination).ScoringRoles, ScoreBandwidth) || !matchesTraffic(e, f, service) {
				continue
			}
			for _, w := range e.Traffic.Windows {
				if !w.At.After(now) && now.Before(w.At.Add(smartexternal.Lifetime)) && bandwidthTickDuration(w) > 0 && !crossesShadowGap(w.Start, w.At, r.gaps) {
					id := smartexternal.Identity{RuntimeID: e.Traffic.RuntimeID, ConfigurationID: e.Traffic.ConfigurationID, CoreVersion: e.CoreVersion}
					row := rowFor(id, e.Network, e.Traffic.Chains, e.Traffic.EndpointID)
					row.set(bandwidthModel, BandwidthReplayScore{})
					row.set(bandwidthTieredDecayModel, BandwidthReplayScore{})
					for _, model := range bandwidthHistoryModels {
						row.set(model.name, BandwidthReplayScore{})
					}
					break
				}
			}
		}
	}

	r.noteFailures(frame, in.roles)
	base := collectBandwidthCandidates(candidateInputs, in.resolver, in.roles, now, allRevocations)
	base = slices.DeleteFunc(base, func(c BandwidthCandidate) bool {
		return crossesShadowGap(c.Evidence.Start, c.Evidence.At, r.gaps)
	})
	var fresh []BandwidthCandidate
	for _, model := range r.report.Models {
		if model.RelativeBonusCoverage == nil {
			continue
		}
		ranked := scoreReplayBandwidthCandidates(base, now, f, model)
		if model.Model == bandwidthModel {
			fresh = ranked
		}
		for _, c := range ranked {
			if c.Points > 0 && scopeMatchesFilter(c.scope(), c.Hosts[0], f) {
				rowFor(c.Identity, c.Network, c.Chains, c.EndpointID).set(model.Model, bandwidthReplayScoreFor(c, c.Points, false))
			}
		}
	}
	allowed := slices.DeleteFunc(base, func(c BandwidthCandidate) bool { return r.failed(c) })
	if len(allowed) != len(base) {
		fresh = scoreBandwidthCandidates(allowed, now)
	}
	for _, c := range fresh {
		if c.Points > 0 && scopeMatchesFilter(c.scope(), c.Hosts[0], f) {
			row := rowFor(c.Identity, c.Network, c.Chains, c.EndpointID)
			for _, model := range bandwidthHistoryModels {
				row.set(model.name, bandwidthReplayScoreFor(c, c.Points, false))
			}
		}
	}
	for _, c := range allowed {
		if now.Before(c.Evidence.EvidenceAt.Add(bandwidthHistoryLifetime)) && scopeMatchesFilter(c.scope(), c.Hosts[0], f) {
			history := r.history[c.ID]
			if history == nil {
				history = &bandwidthProofHistory{}
				r.history[c.ID] = history
			}
			history.add(c, f.Since)
		}
	}
	for id, history := range r.history {
		valid := false
		for i, model := range bandwidthHistoryModels {
			curve := slices.DeleteFunc(history.curves[i], func(p rankedBandwidthProof) bool {
				c := p.candidate
				return !now.Before(c.Evidence.EvidenceAt.Add(bandwidthHistoryLifetime)) || r.failed(c) || replayRevoked(c, revokedFor(c.Identity, c.EndpointID), now)
			})
			history.curves[i] = curve
			if len(curve) > 0 {
				c := curve[0].candidate
				points := bandwidthHistoryWeight * c.RawPoints * math.Exp2(-float64(now.Sub(c.Evidence.EvidenceAt))/float64(model.halfLife))
				rowFor(c.Identity, c.Network, c.Chains, c.EndpointID).set(model.name, bandwidthReplayScoreFor(c, points, true))
				valid = true
			}
		}
		if !valid {
			delete(r.history, id)
		}
	}
	r.summarize(now, rows)
}

func scoreReplayBandwidthCandidates(candidates []BandwidthCandidate, now time.Time, f Filter, model BandwidthReplayModel) []BandwidthCandidate {
	var halfLives map[int]time.Duration
	if model.Model == bandwidthTieredDecayModel {
		halfLives = bandwidthTieredHalfLives
	}
	coverage := model.RelativeBonusCoverage
	return rankBandwidthCandidates(candidates, now, halfLives, func(scope DeliveryScope, host string, alternative, comparable, bonus bool) {
		if !scopeMatchesFilter(scope, host, f) {
			return
		}
		coverage.FreshProofObservations++
		if alternative {
			coverage.WithAlternateExit++
		}
		if comparable {
			coverage.WithComparablePeer++
		}
		if bonus {
			coverage.WithRelativeBonus++
		}
	})
}

func bandwidthReplayScoreFor(c BandwidthCandidate, points float64, historical bool) BandwidthReplayScore {
	scope := c.scope()
	evidence := BandwidthReplayEvidence{Qualification: c.Qualification, ID: c.Evidence.ID, Start: c.Evidence.Start, At: c.Evidence.At, SourceClock: c.Evidence.EvidenceAt, ReceivedAt: c.Evidence.ReceivedAt,
		ScoreClock: c.EvidenceAt, Hosts: c.Hosts, EventIDs: c.EventIDs, Ticks: c.Evidence.Ticks, DownloadBytes: c.Evidence.DownloadBytes,
		BytesPerSecond: c.Evidence.BytesPerSecond, ScoringBytesPerSecond: c.ScoringBytesPerSecond, RawPoints: c.RawPoints, RelativeBonus: c.RelativeBonus}
	if peer := c.Comparison; peer != nil {
		evidence.Peer = &BandwidthReplayPeer{ID: peer.Evidence.ID, Scope: peer.Scope, SourceClock: peer.Evidence.EvidenceAt, ScoringBytesPerSecond: peer.ScoringBytesPerSecond}
	}
	return BandwidthReplayScore{Points: points, Historical: historical, Scope: &scope, Evidence: &evidence}
}

type rankedBandwidthProof struct {
	rank      float64
	candidate BandwidthCandidate
}

// Within one exact revocation scope, decay preserves each curve's ordering.
// A weaker, older proof can never take over a newer, stronger one, including
// after expiry or a same-scope withdrawal. Newer weaker backups can take over.
type bandwidthProofHistory struct {
	curves [len(bandwidthHistoryModels)][]rankedBandwidthProof
}

func (h *bandwidthProofHistory) add(c BandwidthCandidate, epoch time.Time) {
	for i, model := range bandwidthHistoryModels {
		rank := math.Log2(c.RawPoints) + float64(c.Evidence.EvidenceAt.Sub(epoch))/float64(model.halfLife)
		proof := rankedBandwidthProof{rank: rank, candidate: c}
		curve := h.curves[i]
		at := sort.Search(len(curve), func(j int) bool {
			old := curve[j]
			return rank > old.rank || rank == old.rank && c.Evidence.ID <= old.candidate.Evidence.ID
		})
		newer := func(a, b BandwidthCandidate) bool {
			return !a.Evidence.Start.Before(b.Evidence.Start) && !a.Evidence.EvidenceAt.Before(b.Evidence.EvidenceAt)
		}
		if at < len(curve) && curve[at].candidate.Evidence.ID == c.Evidence.ID || slices.ContainsFunc(curve[:at], func(p rankedBandwidthProof) bool { return newer(p.candidate, c) }) {
			continue
		}
		curve = append(curve[:at], slices.DeleteFunc(curve[at:], func(p rankedBandwidthProof) bool { return newer(c, p.candidate) })...)
		h.curves[i] = slices.Insert(curve, at, proof)
	}
}

func (r *BandwidthReplayRow) set(model string, score BandwidthReplayScore) {
	old := r.Scores[model]
	if old == nil || score.Points > old.Points || score.Points == old.Points && score.Evidence != nil && old.Evidence != nil && score.Evidence.ID < old.Evidence.ID {
		r.Scores[model] = &score
	}
}

func replayRevoked(c BandwidthCandidate, revocations []smartexternal.Revocation, now time.Time) bool {
	for _, rev := range revocations {
		if smartexternal.Invalidated(c.Entry, rev, now) {
			return true
		}
	}
	return false
}

func (r *bandwidthReplay) noteFailures(frame ShadowQuality, roles HostRolePolicy) {
	for _, failure := range scoreResponseEvidence(frame.CapabilityScoring.ResponseEvidence, roles, frame.AsOf) {
		if failure.RawPoints < 0 && sourceKind(failure.Scope.SourceIP) != "router_loopback" {
			r.failures[failure.ID] = failure
		}
	}
	for _, task := range frame.Tasks {
		if task.ShadowPenaltyFraction != nil && *task.ShadowPenaltyFraction < 0 && task.PathAttributionConfirmed && sourceKind(task.Evidence.Scope.SourceIP) != "router_loopback" {
			r.failures[task.ID] = CapabilityProof{Scope: task.Evidence.Scope, Hosts: []string{task.Evidence.Host}, EvidenceAt: task.EvidenceAt, FailureScope: "host_on_path"}
		}
	}
}

func (r *bandwidthReplay) failed(c BandwidthCandidate) bool {
	scope := c.scope()
	for _, failure := range r.failures {
		if c.Evidence.Start.After(failure.EvidenceAt) {
			continue
		}
		if sameEvidencePath(failure.Scope, scope) && intersectsHosts(failure.Hosts, c.Hosts) ||
			failure.FailureScope == "exit_confirmed" && sameDeliveryExit(failure.Scope, scope) {
			return true
		}
	}
	return false
}

func (r *bandwidthReplay) summarize(now time.Time, rows map[string]*BandwidthReplayRow) {
	frame := BandwidthReplayFrame{At: now, Rows: make([]BandwidthReplayRow, 0, len(rows))}
	for _, row := range rows {
		frame.Rows = append(frame.Rows, *row)
	}
	sort.Slice(frame.Rows, func(i, j int) bool { return frame.Rows[i].ExitID < frame.Rows[j].ExitID })
	r.report.Clocks++
	r.report.ExitObservations += len(rows)
	for _, row := range frame.Rows {
		if score := row.Scores[bandwidthModel]; score != nil && score.Points > 0 && !row.RecordedRelativeDecision {
			r.report.BandwidthPositiveWithoutDecision++
			best := r.report.StrongestBandwidthWithoutDecision
			if best == nil || score.Points > best.Scores[bandwidthModel].Points {
				r.report.StrongestBandwidthWithoutDecision = &BandwidthReplayExample{At: now, BandwidthReplayRow: row}
			}
		}
		for i := range r.report.Models {
			model := &r.report.Models[i]
			score := row.Scores[model.Model]
			if score == nil {
				model.Missing++
			} else if score.Points == 0 {
				model.Neutral++
			} else {
				model.Positive++
				if model.RelativeBonusCoverage != nil && score.Evidence != nil && score.Evidence.Peer != nil {
					model.RelativeBonusCoverage.ExitObservationsWithRelativeBonus++
				}
				for j := range model.Thresholds {
					threshold := &model.Thresholds[j]
					if score.Points >= threshold.MinimumPoints {
						threshold.Eligible++
					} else {
						threshold.BelowThreshold++
					}
				}
			}
		}
	}
	r.report.Last = frame
	if r.includeFrames {
		r.report.Frames = append(r.report.Frames, frame)
	}
}
