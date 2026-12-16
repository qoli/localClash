package smartobserve

import (
	"math"
	"sort"
	"time"

	"localclash/internal/smartexternal"
)

// A transfer episode can span many ticks, sockets and collector batches. Only
// wholly newer download-producing connections can start another independent
// observation. Older producers lack these ordinals and remain neutral.
type RelativeComparison struct {
	OwnFirstFlow  [2]uint64    `json:"own_first_download_flow"`
	PeerFirstFlow [2]uint64    `json:"peer_first_download_flow"`
	OwnStart      [2]time.Time `json:"own_episode_start"`
	PeerStart     [2]time.Time `json:"peer_episode_start"`
	PeerChain     []string     `json:"peer_chain"`
	Metric        string       `json:"metric"`
	OwnRates      [2]float64   `json:"own_mb_per_second"`
	PeerRates     [2]float64   `json:"peer_mb_per_second"`
	Comparable    bool         `json:"comparable"`
	Reason        string       `json:"reason,omitempty"`
	OwnAt         [2]time.Time `json:"own_sample_at"`
	PeerAt        [2]time.Time `json:"peer_sample_at"`
	OwnFlow       [2]uint64    `json:"own_download_flow"`
	PeerFlow      [2]uint64    `json:"peer_download_flow"`
	SampleIDs     [4]string    `json:"sample_ids"`
	EvidenceAt    time.Time    `json:"evidence_at,omitzero"`
	RawAdvantage  float64      `json:"raw_advantage"`
}

type transferEpisode struct {
	lowerFlow                        uint64
	first, last, peakAt, sustainedAt time.Time
	upperFlow                        uint64
	bytes                            int64
	peak, sustained                  float64
	ids                              []string
}

func recentEpisodes(p *adviceProfile, now time.Time) []transferEpisode {
	var windows []*BandwidthRewardEvidence
	for _, w := range p.windows {
		if w.At.After(now) || !now.Before(w.At.Add(smartexternal.Lifetime)) || w.Download == 0 || w.FirstFlow == 0 || w.LastFlow < w.FirstFlow {
			continue
		}
		windows = append(windows, w)
	}
	sort.Slice(windows, func(i, j int) bool { return windows[i].Sequence < windows[j].Sequence })
	var episodes []transferEpisode
	var consecutive []*BandwidthRewardEvidence
	// A connection may resume after newer sockets have transferred data.
	// Split only where every subsequent producer is newer than the prefix.
	minFuture := make([]uint64, len(windows))
	for i := len(windows) - 1; i >= 0; i-- {
		minFuture[i] = windows[i].FirstFlow
		if i+1 < len(windows) {
			minFuture[i] = min(minFuture[i], minFuture[i+1])
		}
	}
	for i, w := range windows {
		if len(episodes) == 0 || minFuture[i] > episodes[len(episodes)-1].upperFlow {
			episodes = append(episodes, transferEpisode{first: w.Start, lowerFlow: w.FirstFlow})
			consecutive = nil
		}
		e := &episodes[len(episodes)-1]
		e.lowerFlow = min(e.lowerFlow, w.FirstFlow)
		if w.LastFlow > e.upperFlow {
			e.upperFlow = w.LastFlow
		}
		d, _ := time.ParseDuration(w.Duration)
		if d <= 0 {
			continue
		}
		e.last = w.At
		e.bytes += w.Download
		rate := float64(w.Download) / d.Seconds() / 1e6
		if rate >= e.peak {
			e.peak = rate
			e.peakAt = w.At
		}
		e.ids = append(e.ids, w.EventIDs...)
		if n := len(consecutive); n > 0 && (consecutive[n-1].Sequence+1 != w.Sequence || !consecutive[n-1].At.Equal(w.Start)) {
			consecutive = nil
		}
		consecutive = append(consecutive, w)
		if len(consecutive) > 10 {
			consecutive = consecutive[1:]
		}
		if len(consecutive) == 10 {
			var bytes int64
			var elapsed time.Duration
			for _, v := range consecutive {
				bytes += v.Download
				interval, _ := time.ParseDuration(v.Duration)
				elapsed += interval
			}
			// Use the latest continuous delivery rate so a slowdown replaces the earlier rate.
			e.sustainedAt = w.At
			e.sustained = float64(bytes) / elapsed.Seconds() / 1e6
		}
	}
	if len(episodes) > 2 {
		episodes = episodes[len(episodes)-2:]
	}
	return episodes
}

// Compare the two most recent independent deliveries on each path. The slower
// of our samples must beat the faster peer sample. Symmetric relative difference
// is dimensionless and naturally bounded below one.
func relativeAdvantage(a, b []transferEpisode) (advantage float64, evidenceAt time.Time, comparable bool) {
	if len(a) != 2 || len(b) != 2 {
		return 0, time.Time{}, false
	}
	sustained := true
	anySustained := false
	var minSize, maxSize int64 = a[0].bytes, a[0].bytes
	for _, pair := range [][]transferEpisode{a, b} {
		for _, e := range pair {
			sustained = sustained && e.sustained > 0
			anySustained = anySustained || e.sustained > 0
			minSize = min(minSize, e.bytes)
			maxSize = max(maxSize, e.bytes)
		}
	}
	// A short response and a bulk transfer do not demonstrate comparable burst demand.
	if !sustained && (anySustained || float64(maxSize) > 2*float64(minSize)) {
		return 0, time.Time{}, false
	}
	rate := func(e transferEpisode) float64 {
		if sustained {
			return e.sustained
		}
		return e.peak
	}
	low := math.Min(rate(a[0]), rate(a[1]))
	high := math.Max(rate(b[0]), rate(b[1]))
	if low <= high || high <= 0 {
		return 0, time.Time{}, true
	}
	for _, pair := range [][]transferEpisode{a, b} {
		for _, e := range pair {
			at := e.peakAt
			if sustained {
				at = e.sustainedAt
			}
			if evidenceAt.IsZero() || at.Before(evidenceAt) {
				evidenceAt = at
			}
		}
	}
	return (low - high) / (low + high), evidenceAt, true
}

func relativeRewards(rows []AdviceRow, profiles map[string]*adviceProfile, now time.Time, revocations map[smartexternal.Identity][]smartexternal.Revocation) []AdviceRow {
	type sample struct {
		index    int
		episodes []transferEpisode
	}
	revokedFor := indexRevocations(revocations)
	groups := map[string][]sample{}
	episodes := map[string][]transferEpisode{}
	out := append([]AdviceRow{}, rows...)
	for i := range out {
		r := &out[i]
		r.RawPoints, r.Points = 0, 0
		r.Comparisons = nil
		if r.Eligibility != "eligible" || len(r.Chains) < 2 {
			continue
		}
		id := rewardProfileID(r.Identity, r.ServiceMapSHA256, r.SourceIP, r.Service, r.Network, r.AddressFamily, r.Chains, r.EndpointID)
		id = producerSegment(id, r.Identity, r.EndpointID)
		p := profiles[id]
		if p == nil {
			continue
		}
		es, ok := episodes[id]
		if !ok {
			es = recentEpisodes(p, now)
			episodes[id] = es
		}
		r.Eligibility = "needs_comparison"
		if len(es) == 1 {
			r.ConfirmationFlow = es[0].upperFlow
		}
		if len(es) != 2 {
			continue
		}
		proof := r.Entry
		proof.EvidenceStart = es[0].first
		valid := true
		for _, rev := range revokedFor(r.Identity, r.EndpointID) {
			if smartexternal.Invalidated(proof, rev, now) {
				valid = false
				break
			}
		}
		if !valid {
			r.Eligibility = "awaiting_revalidation"
			continue
		}
		key := peerScope(r.Entry, r.Identity, "", 0)
		groups[key] = append(groups[key], sample{i, es})
	}
	for _, group := range groups {
		for _, a := range group {
			r := &out[a.index]
			var peer *sample
			traced := map[string]bool{}
			adv := 1.
			var evidenceAt time.Time
			for j := range group {
				b := &group[j]
				if exitKey(out[b.index].Entry) == exitKey(r.Entry) {
					continue
				}
				v, at, comparable := relativeAdvantage(a.episodes, b.episodes)
				traceKey := digest(out[b.index].Chains)
				if !traced[traceKey] {
					r.Comparisons = append(r.Comparisons, explainRelativeComparison(out[b.index].Chains, a.episodes, b.episodes, v, at, comparable))
					traced[traceKey] = true
				}
				if comparable && v < adv {
					evidenceAt = at
					adv = v
					peer = b
				}
			}
			if peer == nil || adv <= 0 {
				continue
			}
			detail := explainRelativeComparison(out[peer.index].Chains, a.episodes, peer.episodes, adv, evidenceAt, true)
			r.Comparison = &detail
			r.RawPoints = adv
			r.EvidenceStart = a.episodes[0].first
			r.EvidenceAt = evidenceAt
			r.EventIDs = nil
			for _, pair := range [][]transferEpisode{a.episodes, peer.episodes} {
				for _, e := range pair {
					if e.first.Before(r.EvidenceStart) {
						r.EvidenceStart = e.first
					}

					r.EventIDs = append(r.EventIDs, e.ids...)
				}
			}
			r.EventIDs = sortedUnique(r.EventIDs)
			r.ExpiresAt = r.EvidenceAt.Add(smartexternal.Lifetime)
			age := now.Sub(r.EvidenceAt)
			r.Freshness = RewardFreshness{EvidenceAge: age.String(), Factor: math.Exp2(-age.Seconds() / smartexternal.HalfLife.Seconds())}
			r.Points = r.RawPoints * r.Freshness.Factor
			r.Eligibility = "eligible"
		}
	}
	return out
}

func (r AdviceResult) RelativeSnapshot(identity smartexternal.Identity, base uint64) smartexternal.Snapshot {
	return r.applySnapshot(identity, base, r.RelativeRows)
}

func (r AdviceResult) applySnapshot(identity smartexternal.Identity, base uint64, rows []AdviceRow) smartexternal.Snapshot {
	s := r.Snapshot(identity, base)
	s.Mode, s.Model = "apply", smartexternal.RelativeModel
	s.Entries = []smartexternal.Entry{}
	for _, row := range rows {
		if row.Identity == identity && (row.Eligibility == "eligible" || row.Eligibility == "needs_comparison") && len(row.Chains) >= 2 {
			s.Entries = append(s.Entries, row.Entry)
		}
	}
	return s
}
