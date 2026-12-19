package smartobserve

import (
	"bytes"
	"cmp"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"time"

	"localclash/internal/logarchive"
	"localclash/internal/smartexternal"
)

// AdviceEngine reuses complete batches across polls. The journal is indexed by
// ingestion transaction, so late parts update an old batch without a DB scan.
// Restart reads only the recent source-time index, never all observation history.
type AdviceEngine struct {
	batches    map[string][]Event
	txID       int
	generation string
}

type AdviceResult struct {
	EndpointMode  bool         `json:"endpoint_mode,omitempty"`
	ScoringModel  string       `json:"scoring_model,omitempty"`
	BandwidthRows []AdviceRow  `json:"bandwidth_rows,omitempty"`
	SchemaVersion int          `json:"schema_version"`
	Model         string       `json:"model"`
	AdvisoryOnly  bool         `json:"advisory_only"`
	Applied       bool         `json:"applied"`
	AsOf          time.Time    `json:"as_of"`
	HalfLife      string       `json:"half_life"`
	Lifetime      string       `json:"lifetime"`
	Rows          []AdviceRow  `json:"rows"`
	TrafficGaps   []TrafficGap `json:"traffic_gaps"`
	RelativeModel string       `json:"relative_model"`
	RelativeRows  []AdviceRow  `json:"relative_rows"`
	LoadedBatches int          `json:"loaded_batches"`
}

type AdviceRow struct {
	EvidenceOrigin *smartexternal.Identity `json:"evidence_origin,omitempty"`
	Bandwidth      *BandwidthAudit         `json:"bandwidth,omitempty"`
	Comparison     *RelativeComparison     `json:"comparison,omitempty"`
	Comparisons    []RelativeComparison    `json:"comparisons,omitempty"`
	smartexternal.Identity
	smartexternal.Entry
	Eligibility string          `json:"eligibility"`
	Freshness   RewardFreshness `json:"freshness"`
	Missing     []string        `json:"missing,omitempty"`
}

func loadRewardBatch(s *store, key string) ([]Event, error) {
	var events []Event
	if s.managed != nil {
		for _, child := range s.children {
			part, err := loadRewardBatch(child, key)
			if err != nil {
				return nil, err
			}
			events = append(events, part...)
		}
		return events, nil
	}
	b := s.tx.Bucket(trafficBatchBucket)
	if b == nil {
		return events, nil
	}
	c := b.Cursor()
	for k, v := c.Seek([]byte(key)); k != nil && bytes.HasPrefix(k, []byte(key)); k, v = c.Next() {
		if s.live != nil && !s.live(string(v)) {
			continue
		}
		var e Event
		raw := s.tx.Bucket(eventBucket).Get(v)
		if raw == nil {
			return nil, fmt.Errorf("reward batch references missing observation")
		}
		if err := decodeStoredEvent(raw, &e); err != nil {
			return nil, err
		}
		events = append(events, e)
	}
	return events, nil
}

func (a *AdviceEngine) Update(dir string, now time.Time) (AdviceResult, error) {
	return a.update(dir, now, nil)
}

func (a *AdviceEngine) UpdateForController(dir string, now time.Time, controller smartexternal.Status) (AdviceResult, error) {
	return a.update(dir, now, &controller)
}

func (a *AdviceEngine) update(dir string, now time.Time, controller *smartexternal.Status) (AdviceResult, error) {
	resolver, err := loadServiceResolver(dir)
	if err != nil {
		return AdviceResult{}, err
	}
	// One batch of history can supply preceding windows near the expiry edge.
	// A shorter/gapped history remains unknown, never synthesized as zero.
	cutoff := now.Add(-smartexternal.Lifetime - logarchive.SweepInterval)
	loaded := 0
	revocations := map[smartexternal.Identity][]smartexternal.Revocation{}
	initial := a.batches == nil
	err = withStore(dir, false, func(s *store) error {
		generation := string(s.tx.Bucket(metaBucket).Get([]byte("storage_generation")))
		if generation != a.generation {
			a.batches, a.txID, a.generation = nil, 0, generation
			initial = true
		}
		if a.batches == nil {
			a.batches = map[string][]Event{}
			if err := s.visitTraffic(cutoff, time.Time{}, func(events []Event) error {
				if len(events) > 0 {
					a.batches[trafficBatchKey(events[0])] = events
					loaded++
				}
				return nil
			}); err != nil {
				return err
			}
		} else if b := s.tx.Bucket(rewardChangeBucket); b != nil {
			keys := map[string]bool{}
			c := b.Cursor()
			for k, v := c.Seek([]byte(fmt.Sprintf("%020d/", a.txID+1))); k != nil; k, v = c.Next() {
				keys[string(v)] = true
			}
			for key := range keys {
				events, err := loadRewardBatch(s, key)
				if err != nil {
					return err
				}
				a.batches[key] = events
				loaded++
			}
		} else {
			return fmt.Errorf("observation store lacks reward change index; run the updated collector first")
		}
		var err error
		revocations, err = s.rewardRevocations(now)
		if err != nil {
			return err
		}
		a.txID = s.tx.ID()
		return nil
	})
	if err != nil {
		if initial {
			a.batches = nil
		}
		return AdviceResult{}, err
	}
	for key, events := range a.batches {
		recent := false
		for _, e := range events {
			if !e.At.Before(cutoff) {
				recent = true
				break
			}
			for _, w := range e.Traffic.Windows {
				if !w.At.Before(cutoff) {
					recent = true
					break
				}
			}
		}
		if !recent {
			delete(a.batches, key)
		}
	}
	return scoreAdvice(a.batches, resolver, now, controller, revocations, loaded), nil
}

// Both offline replay and the live RAM window use the same scoring and controller projection.
func scoreAdvice(batches map[string][]Event, resolver serviceResolver, now time.Time, controller *smartexternal.Status, revocations map[smartexternal.Identity][]smartexternal.Revocation, loaded int) AdviceResult {
	if controller != nil {
		// The controller owns current holds. A released or pruned hold must
		// still invalidate older delivery that overlaps the withdrawal.
		past := revocations[controller.Identity]
		for i := range past {
			past[i].Until = past[i].At
		}
		revocations[controller.Identity] = append(past, controller.Revocations...)
	}
	// A batch can span several database partitions. Their traversal order
	// must not decide which chain represents a shared endpoint at equal times.
	for _, parts := range batches {
		slices.SortFunc(parts, func(a, b Event) int {
			return cmp.Compare(a.Traffic.PartIndex, b.Traffic.PartIndex)
		})
	}
	out := buildAdvice(batches, resolver, now, revocations)
	candidates := buildBandwidthCandidates(batches, resolver, defaultHostRoles(), now, revocations)
	// A purpose-only controller would share unclassified evidence at full
	// scope. Withhold it, and omit the new field on strict legacy decoders.
	if controller != nil {
		if !controller.SupportsRequestPolicy || !controller.SupportsEvidenceScope {
			candidates = slices.DeleteFunc(candidates, func(c BandwidthCandidate) bool { return c.Qualification != "" })
		} else {
			for i := range candidates {
				kind := candidates[i].Qualification
				if kind == "" {
					kind = "known_bandwidth"
				}
				candidates[i].EvidenceKind = kind
				// The profile ID can outlive a delivery. Only send the
				// immutable audit ID to controllers that accept this field.
				if controller.SupportsProofID {
					candidates[i].ProofID = candidates[i].Evidence.ID
				}
			}
		}
	}
	out.scoreBandwidth(candidates)
	if controller != nil {
		out.forController(*controller)
	}
	out.LoadedBatches = loaded
	return out
}

type adviceProfile struct {
	endpoint, profileID                          string
	latest                                       time.Time
	identity                                     smartexternal.Identity
	source, service, serviceMap, network, family string
	chains                                       []string
	windows                                      map[uint64]*BandwidthRewardEvidence
	hosts                                        map[string]bool
	invalid                                      bool
}

func completeRewardBatch(parts []Event) bool {
	if len(parts) == 0 {
		return false
	}
	t := parts[0].Traffic
	if uint64(len(parts)) != t.PartCount {
		return false
	}
	seen := map[uint64]bool{}
	clocks := map[uint64]TrafficWindow{}
	for _, e := range parts {
		p := e.Traffic
		if p == nil || p.RuntimeID != t.RuntimeID || p.BatchSequence != t.BatchSequence || p.PartCount != t.PartCount || e.CoreVersion != parts[0].CoreVersion || seen[p.PartIndex] {
			return false
		}
		seen[p.PartIndex] = true
		for _, w := range p.Windows {
			if w.At.Before(w.Start) {
				return false
			}
			if old, ok := clocks[w.Sequence]; ok && (old.Duration != w.Duration || !old.Start.Equal(w.Start) || !old.At.Equal(w.At)) {
				return false
			}
			clocks[w.Sequence] = w
		}
	}
	return true
}

func buildAdvice(batches map[string][]Event, resolver serviceResolver, now time.Time, revocations map[smartexternal.Identity][]smartexternal.Revocation) AdviceResult {
	out := AdviceResult{SchemaVersion: 1, Model: smartexternal.Model, AdvisoryOnly: true, AsOf: now, HalfLife: smartexternal.HalfLife.String(), Lifetime: smartexternal.Lifetime.String(), Rows: []AdviceRow{}, TrafficGaps: []TrafficGap{}}
	revokedFor := indexRevocations(revocations)
	profiles := map[string]*adviceProfile{}
	previousBatch := map[string]uint64{}
	keys := make([]string, 0, len(batches))
	for k := range batches {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, key := range keys {
		parts := batches[key]
		if len(parts) == 0 {
			continue
		}
		t := parts[0].Traffic
		if prev := previousBatch[t.RuntimeID]; prev != 0 && t.BatchSequence > prev+1 {
			out.TrafficGaps = append(out.TrafficGaps, TrafficGap{RuntimeID: t.RuntimeID, BatchSequence: t.BatchSequence, Reason: "missing_batches", Expected: t.BatchSequence - prev - 1})
		}
		previousBatch[t.RuntimeID] = t.BatchSequence
		if !completeRewardBatch(parts) {
			out.TrafficGaps = append(out.TrafficGaps, TrafficGap{RuntimeID: t.RuntimeID, BatchSequence: t.BatchSequence, Reason: "incomplete_or_inconsistent_batch", Expected: t.PartCount, Observed: uint64(len(parts))})
			continue
		}
		for _, e := range parts {
			service, _ := resolver.resolve(e.Destination)
			if service == "" || e.SourceIP == "" || len(e.Traffic.Windows) == 0 {
				continue
			}
			identity := smartexternal.Identity{RuntimeID: t.RuntimeID, ConfigurationID: e.Traffic.ConfigurationID, CoreVersion: e.CoreVersion}
			endpoint := e.Traffic.EndpointID
			if endpoint != "" && !validBandwidthScope(e, service) {
				continue
			}
			profileID := rewardProfileID(identity, resolver.hash, e.SourceIP, service, e.Network, e.AddressFamily, e.Traffic.Chains, endpoint)
			id := producerSegment(profileID, identity, endpoint)
			p := profiles[id]
			if p == nil {
				p = &adviceProfile{endpoint: endpoint, profileID: profileID, identity: identity, source: e.SourceIP, service: service, serviceMap: resolver.hash, network: e.Network, family: e.AddressFamily, chains: e.Traffic.Chains, windows: map[uint64]*BandwidthRewardEvidence{}, hosts: map[string]bool{}}
				profiles[id] = p
			}
			if endpoint != "" && e.At.After(p.latest) {
				p.identity = identity
				p.chains = e.Traffic.Chains
				p.latest = e.At
			}
			p.hosts[e.Destination] = true
			for _, w := range e.Traffic.Windows {
				v := p.windows[w.Sequence]
				if v == nil {
					v = &BandwidthRewardEvidence{BatchSequence: t.BatchSequence, Sequence: w.Sequence, SourceIP: e.SourceIP, Start: w.Start, At: w.At, Duration: w.Duration}
					p.windows[w.Sequence] = v
				}
				if v.BatchSequence != t.BatchSequence || !v.At.Equal(w.At) || !v.Start.Equal(w.Start) || v.Duration != w.Duration {
					p.invalid = true
					continue
				}
				if w.Download > 0 && w.FirstFlow > 0 && (v.FirstFlow == 0 || w.FirstFlow < v.FirstFlow) {
					v.FirstFlow = w.FirstFlow
				}
				if w.LastFlow > v.LastFlow {
					v.LastFlow = w.LastFlow
				}
				v.Download += w.Download
				v.Connections += w.Connections
				v.Hosts = append(v.Hosts, e.Destination)
				v.EventIDs = append(v.EventIDs, e.ID)
			}
		}
	}
	for _, p := range profiles {
		seqs := make([]uint64, 0, len(p.windows))
		for seq := range p.windows {
			seqs = append(seqs, seq)
		}
		sort.Slice(seqs, func(i, j int) bool { return seqs[i] < seqs[j] })
		var candidates []smartexternal.Entry
		var history []*BandwidthRewardEvidence
		for _, seq := range seqs {
			w := p.windows[seq]
			if len(history) > 0 {
				prev := history[len(history)-1]
				if prev.Sequence+1 != w.Sequence || !prev.At.Equal(w.Start) {
					history = nil
				}
			}
			history = append(history, w)
			if len(history) > 10 {
				history = history[len(history)-10:]
			}
			if w.Download == 0 || w.At.After(now) || !now.Before(w.At.Add(smartexternal.Lifetime)) {
				continue
			}
			d, err := time.ParseDuration(w.Duration)
			if err != nil || d <= 0 {
				continue
			}
			burst := float64(w.Download) / d.Seconds() / 1e6
			candidate := smartexternal.Entry{EvidenceStart: w.Start, EvidenceAt: w.At, ExpiresAt: w.At.Add(smartexternal.Lifetime), BurstRate: burst, RawPoints: burst, EventIDs: append([]string{}, w.EventIDs...)}
			if len(history) == 10 {
				burstOnly := candidate
				burstOnly.EventIDs = sortedUnique(append([]string{}, candidate.EventIDs...))
				burstOnly.Points = burstOnly.RawPoints * math.Exp2(-now.Sub(w.At).Seconds()/smartexternal.HalfLife.Seconds())
				candidates = append(candidates, burstOnly)
				var total int64
				var duration time.Duration
				candidate.EventIDs = nil
				for _, v := range history {
					total += v.Download
					dd, _ := time.ParseDuration(v.Duration)
					duration += dd
					candidate.EventIDs = append(candidate.EventIDs, v.EventIDs...)
				}
				sustained := float64(total) / duration.Seconds() / 1e6
				candidate.SustainedRate = &sustained
				candidate.RawPoints += sustained
				candidate.EvidenceStart = history[0].Start
			}
			candidate.Points = candidate.RawPoints * math.Exp2(-now.Sub(w.At).Seconds()/smartexternal.HalfLife.Seconds())
			candidate.EventIDs = sortedUnique(candidate.EventIDs)
			candidates = append(candidates, candidate)
		}
		if len(candidates) == 0 {
			continue
		}

		hosts := make([]string, 0, len(p.hosts))
		for host := range p.hosts {
			hosts = append(hosts, host)
		}
		sort.Strings(hosts)
		// One target per wire entry permits a failed host to lose its reward without
		// withdrawing unrelated hosts in the same observed service.
		for _, host := range hosts {
			var best *smartexternal.Entry
			revoked := false
			for i := range candidates {
				v := candidates[i]
				v.SourceIP = p.source
				v.Network = p.network
				v.AddressFamily = p.family
				v.EndpointID = p.endpoint
				v.Chains = p.chains
				v.Hosts = []string{host}
				invalid := false
				for _, r := range revokedFor(p.identity, p.endpoint) {
					if smartexternal.Invalidated(v, r, now) {
						invalid = true
						break
					}
				}
				if invalid {
					revoked = true
					continue
				}
				if best == nil || v.Points > best.Points || v.Points == best.Points && v.EvidenceAt.After(best.EvidenceAt) {
					chosen := v
					best = &chosen
				}
			}
			if best == nil {
				v := candidates[len(candidates)-1]
				v.Points = 0
				best = &v
			}
			e := *best
			e.ID = digest([]string{p.profileID, host})
			e.EndpointID = p.endpoint
			e.SourceIP = p.source
			e.Service = p.service
			e.ServiceMapSHA256 = p.serviceMap
			e.Network = p.network
			e.AddressFamily = p.family
			e.Chains = append([]string{}, p.chains...)
			e.Hosts = []string{host}
			row := AdviceRow{Identity: p.identity, Entry: e, Eligibility: "eligible", Freshness: RewardFreshness{EvidenceAge: now.Sub(e.EvidenceAt).String(), Factor: math.Exp2(-now.Sub(e.EvidenceAt).Seconds() / smartexternal.HalfLife.Seconds())}}
			if revoked && e.Points == 0 {
				row.Eligibility = "awaiting_revalidation"
			}
			if p.endpoint == "" && p.identity.ConfigurationID == "" {
				row.Missing = append(row.Missing, "configuration_id")
			}
			if p.family != "ipv4" && p.family != "ipv6" && p.family != "unknown" {
				row.Missing = append(row.Missing, "address_family")
			}
			if len(p.chains) == 0 {
				row.Missing = append(row.Missing, "full_proxy_chain")
			}
			if p.family == "unknown" {
				row.Missing = append(row.Missing, "destination_address_family")
			}
			if (p.endpoint == "" && p.identity.ConfigurationID == "") || len(p.chains) == 0 || p.invalid || p.family != "ipv4" && p.family != "ipv6" && p.family != "unknown" {
				row.Eligibility = "scope_unknown"
			}
			for _, hop := range p.chains {
				if strings.EqualFold(hop, "DIRECT") || strings.EqualFold(hop, "REJECT") {
					row.Eligibility = "not_proxy_evidence"
				}
			}
			if row.Eligibility != "eligible" {
				row.Points = 0
			}
			out.Rows = append(out.Rows, row)
		}
	}
	sort.Slice(out.Rows, func(i, j int) bool { return out.Rows[i].ID < out.Rows[j].ID })
	out.RelativeModel = smartexternal.RelativeModel
	out.RelativeRows = relativeRewards(out.Rows, profiles, now, revocations)
	return out
}

func (r AdviceResult) Snapshot(identity smartexternal.Identity, baseRevision uint64) smartexternal.Snapshot {
	s := smartexternal.Snapshot{EndpointMode: r.EndpointMode, SchemaVersion: 1, Model: smartexternal.Model, Mode: "observe", Identity: identity, Revision: baseRevision + 1, BaseRevision: baseRevision, AsOf: r.AsOf, Entries: []smartexternal.Entry{}}
	for _, row := range r.Rows {
		if row.Identity == identity && row.Eligibility == "eligible" && row.Points > 0 {
			s.Entries = append(s.Entries, row.Entry)
		}
	}
	return s
}
