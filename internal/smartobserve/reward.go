package smartobserve

import (
	"errors"
	"math"
	"sort"
	"time"
)

// This is a query-time advisory model, not a Smart weight or a routing policy.
// A declared half-life makes old demonstrations lose influence without turning
// idle or application-limited traffic into negative evidence.
const DefaultRewardHalfLife = time.Hour

type RewardPolicy struct {
	Model        string `json:"model"`
	AdvisoryOnly bool   `json:"advisory_only"`
	Applied      bool   `json:"applied"`
	HalfLife     string `json:"half_life"`
	PointBasis   string `json:"point_basis"`
	Formula      string `json:"formula"`
	Aggregation  string `json:"aggregation"`
}

func rewardPolicy(halfLife time.Duration) (RewardPolicy, error) {
	if halfLife < 0 {
		return RewardPolicy{}, errors.New("reward half-life must be positive")
	}
	if halfLife == 0 {
		halfLife = DefaultRewardHalfLife
	}
	return RewardPolicy{
		Model: "positive_bandwidth_v1", AdvisoryOnly: true, Applied: false,
		HalfLife: halfLife.String(), PointBasis: "1 point per decimal MB/s (1000000 bytes/s)",
		Formula:     "max((download_bytes_per_second / 1000000) * 2^(-evidence_age / half_life))",
		Aggregation: "aligned windows per source, service, network and full ordered chain; never sum source peaks or log counts",
	}, nil
}

// Evidence refers to original TrafficSample parts in the persistent table.
// Runtime, version, service and exact chain are supplied by the containing row.
type BandwidthRewardEvidence struct {
	FirstFlow     uint64    `json:"first_download_flow,omitempty"`
	LastFlow      uint64    `json:"last_download_flow,omitempty"`
	BatchSequence uint64    `json:"batch_sequence"`
	Sequence      uint64    `json:"sequence"`
	SourceIP      string    `json:"source_ip"`
	Start         time.Time `json:"start"`
	At            time.Time `json:"at"`
	Duration      string    `json:"duration"`
	Download      int64     `json:"download"`
	DownloadRate  float64   `json:"download_bytes_per_second"`
	Connections   uint64    `json:"connections"`
	Hosts         []string  `json:"hosts"`
	EventIDs      []string  `json:"event_ids"`
}

type RewardFreshness struct {
	EvidenceAge string  `json:"evidence_age"`
	Factor      float64 `json:"factor"`
}

type BandwidthReward struct {
	Service                string                   `json:"service"`
	ServiceBasis           string                   `json:"service_basis"`
	ServiceMapSHA256       string                   `json:"service_map_sha256,omitempty"`
	Network                string                   `json:"network"`
	Chains                 []string                 `json:"chains"`
	RuntimeID              string                   `json:"runtime_id"`
	CoreVersion            string                   `json:"core_version"`
	ChainIdentityBasis     string                   `json:"chain_identity_basis"`
	Status                 string                   `json:"status"`
	RecommendedBonusPoints float64                  `json:"recommended_bonus_points"`
	UndecayedBonusPoints   float64                  `json:"undecayed_bonus_points"`
	Freshness              *RewardFreshness         `json:"freshness"`
	SupportingEvidence     *BandwidthRewardEvidence `json:"supporting_evidence"`
	HistoricalPeak         *BandwidthRewardEvidence `json:"historical_peak"`
	LastObservedAt         time.Time                `json:"last_observed_at"`
	ObservedSourceWindows  uint64                   `json:"observed_source_windows"`
	PositiveSourceWindows  uint64                   `json:"positive_source_windows"`
	PositiveSourceDuration string                   `json:"positive_source_duration"`
	ObservedSources        uint64                   `json:"observed_sources"`
	FutureSourceWindows    uint64                   `json:"future_source_windows"`
	Missing                []string                 `json:"missing"`
}

type rewardWindowKey struct {
	profile, source string
	sequence        uint64
}

type rewardProfile struct {
	row      BandwidthReward
	sources  map[string]bool
	positive time.Duration
}

type bandwidthRewards struct {
	now      time.Time
	halfLife time.Duration
	profiles map[string]*rewardProfile
}

func newBandwidthRewards(now time.Time, policy RewardPolicy) *bandwidthRewards {
	halfLife, _ := time.ParseDuration(policy.HalfLife)
	return &bandwidthRewards{now: now, halfLife: halfLife, profiles: map[string]*rewardProfile{}}
}

// Called only for attributed windows from a complete, clock-consistent batch.
// In particular, do not use the service total: it can mix protocols and chains.
func (b *bandwidthRewards) add(windows map[rewardWindowKey]*BandwidthRewardEvidence, e Event, w TrafficWindow, service, basis, serviceMap string) {
	key := digest([]any{e.Traffic.RuntimeID, e.CoreVersion, serviceMap, service, e.Network, e.Traffic.Chains})
	p := b.profiles[key]
	if p == nil {
		p = &rewardProfile{sources: map[string]bool{}, row: BandwidthReward{
			Service: service, ServiceBasis: basis, ServiceMapSHA256: serviceMap, Network: e.Network,
			Chains: append([]string{}, e.Traffic.Chains...), RuntimeID: e.Traffic.RuntimeID, CoreVersion: e.CoreVersion,
			ChainIdentityBasis: "reported_chain_within_runtime", Status: "neutral_no_positive_evidence",
			Missing: []string{"chain_configuration_fingerprint"},
		}}
		if len(e.Traffic.Chains) == 0 {
			p.row.Status = "neutral_missing_proxy_chain"
			p.row.Missing = append(p.row.Missing, "reported_proxy_chain")
		}
		b.profiles[key] = p
	}
	if p.row.ServiceBasis != basis {
		p.row.ServiceBasis = "mixed"
	}
	wk := rewardWindowKey{profile: key, source: e.SourceIP, sequence: w.Sequence}
	v := windows[wk]
	if v == nil {
		v = &BandwidthRewardEvidence{BatchSequence: e.Traffic.BatchSequence, Sequence: w.Sequence, SourceIP: e.SourceIP, Start: w.Start, At: w.At, Duration: w.Duration}
		windows[wk] = v
	}
	v.Download += w.Download
	v.Connections += w.Connections
	v.Hosts = append(v.Hosts, e.Destination)
	v.EventIDs = append(v.EventIDs, e.ID)
}

func sortedUnique(values []string) []string {
	sort.Strings(values)
	out := values[:0]
	for _, v := range values {
		if len(out) == 0 || out[len(out)-1] != v {
			out = append(out, v)
		}
	}
	return out
}

// Prefer the more recent observation on ties, with a stable source/sequence
// order so archive arrival order and Go map iteration cannot change the proof.
func newerRewardEvidence(a, b *BandwidthRewardEvidence) bool {
	if b == nil {
		return true
	}
	if !a.At.Equal(b.At) {
		return a.At.After(b.At)
	}
	if a.BatchSequence != b.BatchSequence {
		return a.BatchSequence > b.BatchSequence
	}
	if a.Sequence != b.Sequence {
		return a.Sequence > b.Sequence
	}
	return a.SourceIP < b.SourceIP
}

func (b *bandwidthRewards) observeBatch(windows map[rewardWindowKey]*BandwidthRewardEvidence) {
	for key, w := range windows {
		p := b.profiles[key.profile]
		r := &p.row
		r.ObservedSourceWindows++
		p.sources[w.SourceIP] = true
		if w.At.After(r.LastObservedAt) {
			r.LastObservedAt = w.At
		}
		if w.At.After(b.now) {
			r.FutureSourceWindows++
			continue // A future wall clock is not fresh evidence.
		}
		if w.Download == 0 || len(r.Chains) == 0 {
			continue // Idle, unknown or low demand never subtracts points.
		}
		d, _ := time.ParseDuration(w.Duration)
		w.DownloadRate = float64(w.Download) / d.Seconds()
		w.Hosts, w.EventIDs = sortedUnique(w.Hosts), sortedUnique(w.EventIDs)
		r.PositiveSourceWindows++
		p.positive += d
		if r.HistoricalPeak == nil || w.DownloadRate > r.HistoricalPeak.DownloadRate || w.DownloadRate == r.HistoricalPeak.DownloadRate && newerRewardEvidence(w, r.HistoricalPeak) {
			r.HistoricalPeak = w
		}
		age := b.now.Sub(w.At)
		factor := math.Exp2(-float64(age) / float64(b.halfLife))
		base := w.DownloadRate / 1_000_000
		points := base * factor
		if r.SupportingEvidence == nil || points > r.RecommendedBonusPoints || points == r.RecommendedBonusPoints && newerRewardEvidence(w, r.SupportingEvidence) {
			r.RecommendedBonusPoints, r.UndecayedBonusPoints = points, base
			r.SupportingEvidence = w
			r.Freshness = &RewardFreshness{EvidenceAge: age.String(), Factor: factor}
			r.Status = "advisory_positive_evidence"
		}
	}
}

func (b *bandwidthRewards) rows() []BandwidthReward {
	rows := make([]BandwidthReward, 0, len(b.profiles))
	for _, p := range b.profiles {
		r := p.row
		r.ObservedSources, r.PositiveSourceDuration = uint64(len(p.sources)), p.positive.String()
		if r.Status == "neutral_no_positive_evidence" && r.FutureSourceWindows != 0 {
			r.Status = "neutral_future_evidence"
		}
		rows = append(rows, r)
	}
	sort.Slice(rows, func(i, j int) bool {
		a, z := rows[i], rows[j]
		if a.Service != z.Service {
			return a.Service < z.Service
		}
		if a.Network != z.Network {
			return a.Network < z.Network
		}
		if a.RecommendedBonusPoints != z.RecommendedBonusPoints {
			return a.RecommendedBonusPoints > z.RecommendedBonusPoints
		}
		return digest([]any{a.RuntimeID, a.CoreVersion, a.ServiceMapSHA256, a.Chains}) < digest([]any{z.RuntimeID, z.CoreVersion, z.ServiceMapSHA256, z.Chains})
	})
	return rows
}
