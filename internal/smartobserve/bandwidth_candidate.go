package smartobserve

import (
	"math"
	"net/netip"
	"slices"
	"sort"
	"strings"
	"time"

	"localclash/internal/smartexternal"
)

const bandwidthMinimumBytes = 1_000_000
const bandwidthRelativeLimit = .15
const unclassifiedWeight = .5

const (
	unclassifiedSustained = "unclassified_sustained"
	unclassifiedRepeated  = "unclassified_distinct_flows"
)

var bandwidthScales = []struct {
	ticks      int
	confidence float64
}{
	{1, .20},
	{5, .45},
	{10, .65},
}

type BandwidthCandidate struct {
	smartexternal.Identity
	smartexternal.Entry
	Evidence              DeliveryProof                `json:"delivery_evidence"`
	ScoringBytesPerSecond float64                      `json:"scoring_bytes_per_second"`
	Confidence            float64                      `json:"confidence"`
	Qualification         string                       `json:"qualification,omitempty"`
	RelativeBonus         float64                      `json:"relative_bonus_fraction"`
	Comparison            *BandwidthComparisonEvidence `json:"relative_evidence,omitempty"`
	validFrom             time.Time
}

type BandwidthComparisonEvidence struct {
	Scope                 DeliveryScope `json:"evidence_scope"`
	Evidence              DeliveryProof `json:"delivery_evidence"`
	ScoringBytesPerSecond float64       `json:"scoring_bytes_per_second"`
}

func (c BandwidthCandidate) scope() DeliveryScope {
	return DeliveryScope{EndpointID: c.EndpointID, Identity: c.Identity, SourceIP: c.SourceIP, Service: c.Service, Network: c.Network, AddressFamily: c.AddressFamily, Chains: c.Chains}
}

// Keep entry IDs stable across scoring models for the same request scope.
func rewardProfileID(id smartexternal.Identity, serviceMap, source, service, network, family string, chains []string, endpoint string) string {
	if endpoint != "" {
		return digest([]any{"endpoint-v1", endpoint, serviceMap, source, service, network, family})
	}
	return digest([]any{id.RuntimeID, id.ConfigurationID, id.CoreVersion, serviceMap, source, service, network, family, chains})
}

func validBandwidthScope(e Event, service string) bool {
	t := e.Traffic
	if t == nil || t.RuntimeID == "" || (t.EndpointID == "" && t.ConfigurationID == "") || (t.EndpointID != "" && !smartexternal.ValidEndpointID(t.EndpointID)) || e.CoreVersion == "" || service == "" || len(t.Chains) < 2 {
		return false
	}
	ip, err := netip.ParseAddr(e.SourceIP)
	if err != nil || ip.Unmap().String() != e.SourceIP || ip.IsLoopback() {
		return false
	}
	if _, err := observationHost(e.Destination); err != nil {
		return false
	}
	if e.Network != "tcp" && e.Network != "udp" || e.AddressFamily != "ipv4" && e.AddressFamily != "ipv6" && e.AddressFamily != "unknown" {
		return false
	}
	for _, hop := range t.Chains {
		if hop == "" || strings.EqualFold(hop, "DIRECT") || strings.EqualFold(hop, "REJECT") {
			return false
		}
	}
	return true
}

type bandwidthTick struct {
	TrafficWindow
	measured   time.Duration
	receivedAt time.Time
	eventID    string
	cell       *TrafficSample
	otherIDs   []string
	seenCells  map[string]bool
	producers  [][2]uint64
}

type bandwidthCandidateProfile struct {
	unclassified bool
	identity     smartexternal.Identity
	entry        smartexternal.Entry
	ticks        map[uint64]bandwidthTick
}

// Only unclassified DNS names may earn the lower confidence. Explicit host
// roles (including custom rules) and request-only control hints take priority.
func unclassifiedBandwidthHost(e Event, role HostRoleMatch, policy *smartexternal.RequestPolicy) bool {
	host := role.Host
	if role.Basis != "unclassified" || !strings.Contains(host, ".") || strings.Contains(host, "..") || strings.HasPrefix(host, ".") {
		return false
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return false
	}
	purpose, _ := policy.Match(host, e.Traffic.Chains[1:])
	return purpose != "communication" && purpose != "latency"
}

func buildBandwidthCandidates(batches map[string][]Event, resolver serviceResolver, roles HostRolePolicy, now time.Time, revocations map[smartexternal.Identity][]smartexternal.Revocation) []BandwidthCandidate {
	return scoreBandwidthCandidates(collectBandwidthCandidates(batches, resolver, roles, now, revocations), now)
}

// Keep all qualified demonstrations available for offline evaluation with a
// different decay. Entry.Points still reports the short-lived applied value.
func collectBandwidthCandidates(batches map[string][]Event, resolver serviceResolver, roles HostRolePolicy, now time.Time, revocations map[smartexternal.Identity][]smartexternal.Revocation) []BandwidthCandidate {
	revokedFor := indexRevocations(revocations)
	profiles := map[string]*bandwidthCandidateProfile{}
	policy := defaultRequestPolicy()
	for _, parts := range batches {
		ready := bandwidthBatchReady(parts, now)
		if ready.IsZero() {
			continue
		}
		for _, e := range parts {
			service, _ := resolver.resolve(e.Destination)
			if e.ID == "" || !validBandwidthScope(e, service) || len(e.Traffic.Windows) == 0 {
				continue
			}
			role := roles.match(e.Destination)
			unclassified := !slices.Contains(role.ScoringRoles, ScoreBandwidth)
			if unclassified && !unclassifiedBandwidthHost(e, role, policy) {
				continue
			}
			t := e.Traffic
			identity := smartexternal.Identity{RuntimeID: t.RuntimeID, ConfigurationID: t.ConfigurationID, CoreVersion: e.CoreVersion}
			profileID := rewardProfileID(identity, resolver.hash, e.SourceIP, service, e.Network, e.AddressFamily, t.Chains, t.EndpointID)
			id := digest([]string{profileID, e.Destination})
			segment := producerSegment(id, identity, t.EndpointID)
			p := profiles[segment]
			if p == nil {
				p = &bandwidthCandidateProfile{unclassified: unclassified, identity: identity, ticks: map[uint64]bandwidthTick{}, entry: smartexternal.Entry{EndpointID: t.EndpointID, ID: id, SourceIP: e.SourceIP, Service: service, ServiceMapSHA256: resolver.hash,
					Network: e.Network, AddressFamily: e.AddressFamily, Chains: slices.Clone(t.Chains), Hosts: []string{e.Destination}}}
				profiles[segment] = p
			}
			for _, w := range t.Windows {
				if w.At.After(now) {
					continue
				}
				tick := bandwidthTick{TrafficWindow: w, measured: bandwidthTickDuration(w), receivedAt: ready, eventID: e.ID, cell: t}
				if old, duplicate := p.ticks[w.Sequence]; duplicate {
					tick = mergeEndpointTick(old, tick)
				}
				p.ticks[w.Sequence] = tick
			}
		}
	}
	ids := make([]string, 0, len(profiles))
	for id := range profiles {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	var out []BandwidthCandidate
	for _, id := range ids {
		p := profiles[id]
		validFrom, onHold := bandwidthRevocationBoundary(p.entry, revokedFor(p.identity, p.entry.EndpointID), now)
		if onHold {
			continue
		}
		ticks := make([]bandwidthTick, 0, len(p.ticks))
		for _, tick := range p.ticks {
			if tick.measured > 0 && tick.Download > 0 && !tick.Start.Before(validFrom) {
				ticks = append(ticks, tick)
			}
		}
		sort.Slice(ticks, func(i, j int) bool { return ticks[i].Sequence < ticks[j].Sequence })
		var contiguous int
		var previous *bandwidthTick
		for i, tick := range ticks {
			if i > 0 && tick.Sequence == ticks[i-1].Sequence+1 && tick.Start.Equal(ticks[i-1].At) {
				contiguous++
			} else {
				contiguous = 1
			}
			// Keep only the preceding fast, attributable sample. Disjoint
			// producer ranges prove different flows, not different tasks.
			// Bound the pair by the same horizon as a ten-tick proof.
			if p.unclassified && tick.FirstFlow > 0 && tick.LastFlow >= tick.FirstFlow && tick.Download >= bandwidthMinimumBytes {
				if previous != nil && tick.Sequence-previous.Sequence < 10 && !tick.Start.Before(previous.At) &&
					tick.At.Sub(previous.Start) <= 10*time.Second &&
					(previous.LastFlow < tick.FirstFlow || tick.LastFlow < previous.FirstFlow) {
					pair := []bandwidthTick{*previous, tick}
					if c, ok := bandwidthDemonstration(p, pair, bandwidthScales[0].confidence, validFrom, now); ok {
						out = append(out, c)
					}
				}
				previous = &ticks[i]
			}
			for _, scale := range bandwidthScales {
				if scale.ticks > contiguous {
					break
				}
				if p.unclassified && scale.ticks == 1 {
					continue
				}
				span := ticks[i-scale.ticks+1 : i+1]
				if c, ok := bandwidthDemonstration(p, span, scale.confidence, validFrom, now); ok {
					out = append(out, c)
				}
			}
		}
	}
	return out
}

func bandwidthBatchReady(parts []Event, now time.Time) time.Time {
	if len(parts) == 0 || parts[0].Traffic == nil || !completeRewardBatch(parts) {
		return time.Time{}
	}
	var ready time.Time
	for _, e := range parts {
		if e.At.IsZero() || e.At.After(now) || e.ReceivedAt.IsZero() || e.ReceivedAt.After(now) {
			return time.Time{}
		}
		ready = maxTime(ready, e.ReceivedAt)
	}
	return ready
}

func bandwidthTickDuration(w TrafficWindow) time.Duration {
	d, err := time.ParseDuration(w.Duration)
	wall := w.At.Sub(w.Start)
	if err != nil || w.Start.IsZero() || d <= 0 || wall <= 0 || max(d-wall, wall-d) > max(time.Millisecond, d/1000) {
		return 0
	}
	return d
}

func bandwidthRevocationBoundary(entry smartexternal.Entry, revocations []smartexternal.Revocation, now time.Time) (time.Time, bool) {
	var from time.Time
	// The scope-only template starts at zero, so every matching earlier
	// revocation contributes its cutoff even after the hold has ended.
	for _, revocation := range revocations {
		if revocation.At.IsZero() || revocation.At.After(now) || !smartexternal.Invalidated(entry, revocation, now) {
			continue
		}
		if now.Before(revocation.Until) {
			return time.Time{}, true
		}
		from = maxTime(from, revocation.At)
	}
	return from, false
}

func bandwidthDemonstration(p *bandwidthCandidateProfile, span []bandwidthTick, confidence float64, validFrom, now time.Time) (BandwidthCandidate, bool) {
	qualification := ""
	if p.unclassified {
		confidence *= unclassifiedWeight
		qualification = unclassifiedSustained
		if len(span) == 2 {
			qualification = unclassifiedRepeated
		}
	}
	first, last := span[0], span[len(span)-1]
	proof := DeliveryProof{Start: first.Start, At: last.At, EvidenceAt: first.At, Ticks: len(span), Hosts: p.entry.Hosts,
		FreshnessBasis: "oldest_positive_tick_of_demonstration", CounterBasis: "reported_outer_tracker_payload_deltas_unverified_endpoint", TaskIdentityBasis: "unknown_application_task"}
	var elapsed time.Duration
	var tickRates [10]float64
	producerKnown := true
	for i, w := range span {
		if w.Download > math.MaxInt64-proof.DownloadBytes || w.measured > time.Duration(math.MaxInt64)-elapsed {
			return BandwidthCandidate{}, false
		}
		elapsed += w.measured
		proof.DownloadBytes += w.Download
		seconds := max(w.measured, w.At.Sub(w.Start), time.Second).Seconds()
		tickRates[i] = float64(w.Download) / seconds
		if w.FirstFlow == 0 || w.LastFlow < w.FirstFlow {
			producerKnown = false
		}
		if proof.FirstProducer == 0 || w.FirstFlow < proof.FirstProducer {
			proof.FirstProducer = w.FirstFlow
		}
		proof.LastProducer = max(proof.LastProducer, w.LastFlow)
	}
	if proof.DownloadBytes < bandwidthMinimumBytes {
		return BandwidthCandidate{}, false
	}
	normalized := max(elapsed, proof.At.Sub(proof.Start), time.Duration(proof.Ticks)*time.Second)
	proof.BytesPerSecond = float64(proof.DownloadBytes) / normalized.Seconds()
	rates := tickRates[:len(span)]
	slices.Sort(rates)
	// The lower median makes persistent evidence depend on delivery throughout
	// the span, even if a few fast ticks dominate the arithmetic mean.
	scoringRate := min(proof.BytesPerSecond, rates[(len(rates)-1)/2])
	raw := bandwidthPoints(scoringRate, confidence) / 100
	if raw == 0 {
		return BandwidthCandidate{}, false
	}
	if !producerKnown {
		proof.FirstProducer, proof.LastProducer = 0, 0
	}
	for _, w := range span {
		proof.ReceivedAt = maxTime(proof.ReceivedAt, w.receivedAt)
		proof.EventIDs = append(proof.EventIDs, w.eventID)
		proof.EventIDs = append(proof.EventIDs, w.otherIDs...)
	}
	proof.EventIDs = sortedUnique(proof.EventIDs)
	proof.Duration = elapsed.String()
	proof.ID = digest([]any{p.entry.ID, first.Sequence, last.Sequence, proof.Start, proof.At, proof.Duration, proof.DownloadBytes, proof.EventIDs})
	proof.Freshness, proof.ExpiresAt = deliveryFreshness(proof.EvidenceAt, now)
	proof.FreshEligible = proof.Freshness.Factor > 0
	proof.FreshMBPerSecond = proof.BytesPerSecond / 1e6 * proof.Freshness.Factor
	entry := p.entry
	identity := p.identity
	if entry.EndpointID != "" {
		// Events may span a rename/reload. The last contributing cell supplies
		// diagnostic labels. Every contributing event ID stays in the proof.
		entry.Chains = slices.Clone(last.cell.Chains)
		identity.ConfigurationID = last.cell.ConfigurationID
	}
	entry.RawPoints, entry.Points = raw, raw*proof.Freshness.Factor
	entry.BurstRate = rates[len(rates)-1] / 1e6
	if proof.Ticks > 1 && qualification != unclassifiedRepeated {
		sustained := proof.BytesPerSecond / 1e6
		entry.SustainedRate = &sustained
	}
	entry.EvidenceStart, entry.EvidenceAt, entry.ExpiresAt = proof.Start, proof.EvidenceAt, proof.ExpiresAt
	entry.EventIDs = proof.EventIDs
	return BandwidthCandidate{Identity: identity, Entry: entry, Evidence: proof, ScoringBytesPerSecond: scoringRate, Confidence: confidence, Qualification: qualification, validFrom: validFrom}, true
}

func scoreBandwidthCandidates(candidates []BandwidthCandidate, now time.Time) []BandwidthCandidate {
	return rankBandwidthCandidates(candidates, now, nil, nil)
}

func rankBandwidthCandidates(candidates []BandwidthCandidate, now time.Time, tieredHalfLives map[int]time.Duration,
	observePeer func(scope DeliveryScope, host string, hasAlternateExit, hasComparablePeer, hasBonus bool)) []BandwidthCandidate {
	groups := map[string]map[string]*BandwidthCandidate{}
	keys := make([]string, len(candidates))
	for i := range candidates {
		p := &candidates[i]
		if p.Points <= 0 || p.AddressFamily == "unknown" || p.Qualification != "" {
			continue
		}
		key := peerScope(p.Entry, p.Identity, p.Hosts[0], p.Evidence.Ticks)
		keys[i] = key
		if groups[key] == nil {
			groups[key] = map[string]*BandwidthCandidate{}
		}
		peers := groups[key]
		node := exitKey(p.Entry)
		if strongerBandwidthPeer(p, peers[node]) {
			peers[node] = p
		}
	}
	best := map[string]BandwidthCandidate{}
	for i, p := range candidates {
		if p.Points <= 0 {
			continue
		}
		var peer *BandwidthCandidate
		peers := groups[keys[i]]
		for node, other := range peers {
			if node != exitKey(p.Entry) && comparableBandwidthEvidence(p.Evidence, other.Evidence) && strongerBandwidthPeer(other, peer) {
				peer = other
			}
		}
		halfLife := smartexternal.HalfLife
		if tierHalfLife := tieredHalfLives[p.Evidence.Ticks]; tierHalfLife > 0 {
			halfLife = tierHalfLife
			p.Points = p.RawPoints * bandwidthDecayFactor(p.EvidenceAt, now, halfLife)
		}
		if peer != nil {
			p = withBandwidthComparison(p, *peer, now, halfLife)
		}
		if observePeer != nil {
			observePeer(p.scope(), p.Hosts[0], len(peers) > 1, peer != nil, p.Comparison != nil)
		}
		old, ok := best[p.ID]
		if !ok || p.Points > old.Points || p.Points == old.Points && (p.EvidenceAt.After(old.EvidenceAt) || p.EvidenceAt.Equal(old.EvidenceAt) && p.Evidence.ID < old.Evidence.ID) {
			best[p.ID] = p
		}
	}
	out := make([]BandwidthCandidate, 0, len(best))
	for _, p := range best {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func strongerBandwidthPeer(p, old *BandwidthCandidate) bool {
	return old == nil || p.ScoringBytesPerSecond > old.ScoringBytesPerSecond || p.ScoringBytesPerSecond == old.ScoringBytesPerSecond &&
		(p.EvidenceAt.After(old.EvidenceAt) || p.EvidenceAt.Equal(old.EvidenceAt) && p.Evidence.ID < old.Evidence.ID)
}

func comparableBandwidthEvidence(a, b DeliveryProof) bool {
	// Even a qualified transfer can have a very different volume or duration.
	// Avoid comparing a small response with a bulk transfer of the same tier.
	aDuration, bDuration := a.At.Sub(a.Start), b.At.Sub(b.Start)
	return float64(max(a.DownloadBytes, b.DownloadBytes)) <= 2*float64(min(a.DownloadBytes, b.DownloadBytes)) &&
		float64(max(aDuration, bDuration)) <= 2*float64(min(aDuration, bDuration))
}

func withBandwidthComparison(own, peer BandwidthCandidate, now time.Time, halfLife time.Duration) BandwidthCandidate {
	a, b := own.ScoringBytesPerSecond, peer.ScoringBytesPerSecond
	if a <= b {
		return own
	}
	start := minTime(own.EvidenceStart, peer.EvidenceStart)
	if start.Before(own.validFrom) {
		return own
	}
	at := minTime(own.EvidenceAt, peer.EvidenceAt)
	bonus := bandwidthRelativeLimit * (a - b) / (a + b)
	raw := own.RawPoints * (1 + bonus)
	points := raw * bandwidthDecayFactor(at, now, halfLife)
	if points <= own.Points {
		return own
	}
	own.RelativeBonus = bonus
	own.Comparison = &BandwidthComparisonEvidence{Scope: peer.scope(), Evidence: peer.Evidence, ScoringBytesPerSecond: b}
	own.EvidenceStart, own.EvidenceAt, own.ExpiresAt = start, at, at.Add(smartexternal.Lifetime)
	own.RawPoints, own.Points = raw, points
	own.EventIDs = sortedUnique(append(slices.Clone(own.EventIDs), peer.EventIDs...))
	return own
}

func bandwidthDecayFactor(at, now time.Time, halfLife time.Duration) float64 {
	if at.IsZero() || now.Before(at) || !now.Before(at.Add(smartexternal.Lifetime)) {
		return 0
	}
	return math.Exp2(-now.Sub(at).Seconds() / halfLife.Seconds())
}

// A managed exit may legitimately appear in two pools during the same tick.
// Combine unique cells once, under the producer's original measurement clock.
// An identical scope, a clock mismatch, or overlapping producer IDs cannot
// establish independent delivery. Preserve the legacy duplicate rejection.
func mergeEndpointTick(a, b bandwidthTick) bandwidthTick {
	invalid := bandwidthTick{TrafficWindow: TrafficWindow{Sequence: b.Sequence}}
	if a.measured == 0 || b.measured != a.measured || a.cell == nil || b.cell == nil ||
		a.cell.EndpointID == "" || a.cell.EndpointID != b.cell.EndpointID || a.cell.BatchSequence != b.cell.BatchSequence ||
		!a.Start.Equal(b.Start) || !a.At.Equal(b.At) || b.Download > math.MaxInt64-a.Download {
		return invalid
	}
	key := func(t *TrafficSample) string { return digest([]any{t.ConfigurationID, t.Chains}) }
	if a.seenCells == nil {
		a.seenCells = map[string]bool{key(a.cell): true}
	}
	k := key(b.cell)
	if a.seenCells[k] || a.eventID == b.eventID || slices.Contains(a.otherIDs, b.eventID) {
		return invalid
	}
	a.seenCells[k] = true
	if b.Download == 0 {
		return a
	}
	if a.Download == 0 {
		b.seenCells = a.seenCells
		return b
	}
	if a.FirstFlow == 0 || b.FirstFlow == 0 || a.LastFlow < a.FirstFlow || b.LastFlow < b.FirstFlow {
		return invalid
	}
	// Preserve individual ranges so a third disjoint cell between two existing
	// ranges gives the same result in every batch order.
	if len(a.producers) == 0 {
		a.producers = append(a.producers, [2]uint64{a.FirstFlow, a.LastFlow})
	}
	for _, r := range a.producers {
		if r[0] <= b.LastFlow && b.FirstFlow <= r[1] {
			return invalid
		}
	}
	a.producers = append(a.producers, [2]uint64{b.FirstFlow, b.LastFlow})
	a.FirstFlow = min(a.FirstFlow, b.FirstFlow)
	a.LastFlow = max(a.LastFlow, b.LastFlow)
	if b.eventID < a.eventID {
		a.eventID, b.eventID = b.eventID, a.eventID
		a.cell = b.cell
	}
	a.otherIDs = append(a.otherIDs, b.eventID)
	a.Download += b.Download
	a.receivedAt = maxTime(a.receivedAt, b.receivedAt)
	return a
}
