package smartobserve

import (
	"encoding/json"
	"errors"
	"math"
	"reflect"
	"sort"
	"strings"
	"time"

	"localclash/internal/smartexternal"
)

const DecisionPrefix = "[LocalClashRewardDecision] "

// DecisionRecord is a local audit, never part of the controller PUT payload.
// One comparison per part keeps records within the existing archive format.
type DecisionRecord struct {
	EndpointID     string                  `json:"endpoint_id,omitempty"`
	EvidenceOrigin *smartexternal.Identity `json:"evidence_origin,omitempty"`
	ScoringModel   string                  `json:"scoring_model,omitempty"`
	Bandwidth      *BandwidthAudit         `json:"bandwidth,omitempty"`
	SchemaVersion  int                     `json:"schema_version"`
	DecisionID     string                  `json:"decision_id"`
	At             time.Time               `json:"at"`
	smartexternal.Identity
	Revision         uint64              `json:"revision"`
	Mode             string              `json:"mode"`
	EntryID          string              `json:"entry_id"`
	SourceIP         string              `json:"source_ip"`
	Service          string              `json:"service"`
	ServiceMapSHA256 string              `json:"service_map_sha256,omitempty"`
	Network          string              `json:"network"`
	AddressFamily    string              `json:"address_family"`
	Chains           []string            `json:"chains"`
	Hosts            []string            `json:"hosts"`
	Eligibility      string              `json:"eligibility"`
	InSnapshot       bool                `json:"in_snapshot"`
	Points           float64             `json:"points_as_of"`
	EvidenceAt       time.Time           `json:"evidence_at,omitzero"`
	ExpiresAt        time.Time           `json:"expires_at,omitzero"`
	PartIndex        int                 `json:"part_index"`
	PartCount        int                 `json:"part_count"`
	Comparison       *RelativeComparison `json:"comparison,omitempty"`
	Change           DecisionChange      `json:"change"`
}

type DecisionChange struct {
	NewOwnIndependentDelivery             bool     `json:"new_own_independent_delivery"`
	NewPeerIndependentDelivery            bool     `json:"new_peer_independent_delivery"`
	PreviousRevision                      *uint64  `json:"previous_revision,omitempty"`
	PreviousPoints                        *float64 `json:"previous_effective_points,omitempty"`
	Reasons                               []string `json:"reasons"`
	ComparisonSetChanged                  bool     `json:"comparison_set_changed"`
	NewIndependentDelivery                bool     `json:"new_independent_delivery"`
	IndependentDeliveryKnown              bool     `json:"independent_delivery_known"`
	IncreaseWithoutNewIndependentDelivery bool     `json:"increase_without_new_independent_delivery"`
}

type decisionHistory struct {
	at                 time.Time
	identity           smartexternal.Identity
	revision           uint64
	rows               map[string]AdviceRow
	withoutComparisons int
}

func explainRelativeComparison(chain []string, own, peer []transferEpisode, raw float64, at time.Time, comparable bool) RelativeComparison {
	c := RelativeComparison{PeerChain: chain, Comparable: comparable, RawAdvantage: raw, EvidenceAt: at, Metric: "burst"}
	sustained, anySustained := true, false
	for _, pair := range [][]transferEpisode{own, peer} {
		for _, e := range pair {
			sustained = sustained && e.sustained > 0
			anySustained = anySustained || e.sustained > 0
		}
	}
	if sustained {
		c.Metric = "sustained"
	} else if anySustained {
		c.Metric, c.Reason = "mixed", "mixed_burst_sustained"
	} else if !comparable {
		c.Reason = "transfer_size_not_comparable"
	}
	for i := 0; i < 2; i++ {
		a, b := own[i], peer[i]
		c.OwnRates[i], c.PeerRates[i] = a.peak, b.peak
		c.OwnAt[i], c.PeerAt[i] = a.peakAt, b.peakAt
		if sustained {
			c.OwnRates[i], c.PeerRates[i] = a.sustained, b.sustained
			c.OwnAt[i], c.PeerAt[i] = a.sustainedAt, b.sustainedAt
		}
		c.OwnFlow[i], c.PeerFlow[i] = a.upperFlow, b.upperFlow
		c.OwnFirstFlow[i], c.PeerFirstFlow[i] = a.lowerFlow, b.lowerFlow
		c.OwnStart[i], c.PeerStart[i] = a.first, b.first
		c.SampleIDs[i] = digest([]any{a.upperFlow, c.OwnRates[i], c.OwnAt[i], sortedUnique(append([]string{}, a.ids...))})
		c.SampleIDs[i+2] = digest([]any{b.upperFlow, c.PeerRates[i], c.PeerAt[i], sortedUnique(append([]string{}, b.ids...))})
	}
	if comparable && raw == 0 {
		c.Reason = "no_strict_delivery_advantage"
		for _, sampleAt := range []time.Time{c.OwnAt[0], c.OwnAt[1], c.PeerAt[0], c.PeerAt[1]} {
			if c.EvidenceAt.IsZero() || sampleAt.Before(c.EvidenceAt) {
				c.EvidenceAt = sampleAt
			}
		}
	}
	return c
}

func comparisonMap(row AdviceRow) map[string]RelativeComparison {
	out := map[string]RelativeComparison{}
	for _, c := range row.Comparisons {
		out[digest(c.PeerChain)] = c
	}
	return out
}

func decisionChange(old AdviceRow, present bool, previous decisionHistory, row AdviceRow, now time.Time) DecisionChange {
	change := DecisionChange{Reasons: []string{}}
	if !present {
		change.Reasons = append(change.Reasons, "comparison_history_unavailable")
		return change
	}
	value := 0.0
	if !now.Before(old.EvidenceAt) && now.Before(old.ExpiresAt) {
		value = old.RawPoints * math.Exp2(-now.Sub(old.EvidenceAt).Seconds()/smartexternal.HalfLife.Seconds())
	}
	change.PreviousRevision, change.PreviousPoints = &previous.revision, &value
	before, after := comparisonMap(old), comparisonMap(row)
	change.IndependentDeliveryKnown = len(before) > 0 && len(after) > 0
	change.ComparisonSetChanged = len(before) != len(after)
	for key, c := range before {
		if _, ok := after[key]; !ok {
			change.ComparisonSetChanged = true
			if c.Comparable && !c.EvidenceAt.IsZero() && !now.Before(c.EvidenceAt.Add(smartexternal.Lifetime)) {
				change.Reasons = append(change.Reasons, "comparison_evidence_expired")
			}
		}
	}
	for key, c := range after {
		prior, ok := before[key]
		if !ok {
			change.ComparisonSetChanged = true
			change.IndependentDeliveryKnown = false
			continue
		}
		newOwn, ownKnown := independentEpisodeChange(prior.OwnFirstFlow[1], prior.OwnFlow[1], prior.OwnStart[1], c.OwnFirstFlow[1], c.OwnStart[1])
		newPeer, peerKnown := independentEpisodeChange(prior.PeerFirstFlow[1], prior.PeerFlow[1], prior.PeerStart[1], c.PeerFirstFlow[1], c.PeerStart[1])
		change.NewOwnIndependentDelivery = change.NewOwnIndependentDelivery || newOwn
		change.NewPeerIndependentDelivery = change.NewPeerIndependentDelivery || newPeer
		change.IndependentDeliveryKnown = change.IndependentDeliveryKnown && ownKnown && peerKnown
		if c.SampleIDs != prior.SampleIDs {
			change.Reasons = append(change.Reasons, "delivery_evidence_changed")
		}
		if c.Comparable != prior.Comparable || c.Metric != prior.Metric {
			change.Reasons = append(change.Reasons, "comparability_changed")
		}
	}
	if change.ComparisonSetChanged {
		change.Reasons = append(change.Reasons, "comparison_set_changed")
	}
	change.NewIndependentDelivery = change.NewOwnIndependentDelivery || change.NewPeerIndependentDelivery
	if change.NewIndependentDelivery {
		change.Reasons = append(change.Reasons, "new_independent_delivery")
	}
	if old.Eligibility != row.Eligibility {
		change.Reasons = append(change.Reasons, "eligibility_changed")
	}
	if row.Eligibility == "awaiting_revalidation" {
		change.Reasons = append(change.Reasons, "scoped_revocation")
	}
	if row.Eligibility == "not_in_snapshot" {
		reason := "scope_no_longer_eligible"
		if !now.Before(old.ExpiresAt) {
			reason = "evidence_expired"
		}
		change.Reasons = append(change.Reasons, reason)
	}
	if !sameBandwidthProof(old.Bandwidth, row.Bandwidth) {
		change.Reasons = append(change.Reasons, "delivery_evidence_changed")
	} else if reflect.DeepEqual(old.Comparisons, row.Comparisons) && now.After(previous.at) {
		change.Reasons = append(change.Reasons, "time_decay")
	}
	change.IncreaseWithoutNewIndependentDelivery = row.Points > value && change.IndependentDeliveryKnown && !change.NewIndependentDelivery
	if change.IncreaseWithoutNewIndependentDelivery {
		change.Reasons = append(change.Reasons, "increase_without_new_independent_delivery")
	}
	change.Reasons = sortedUnique(change.Reasons)
	return change
}

// Growing the producer range inside an existing episode is not another
// independent delivery. Older audit formats lack this fence and stay unknown.
func independentEpisodeChange(oldFirst, oldUpper uint64, oldStart time.Time, first uint64, start time.Time) (bool, bool) {
	if oldFirst == 0 || oldUpper == 0 || first == 0 || oldStart.IsZero() || start.IsZero() {
		return false, false
	}
	if first <= oldUpper {
		return false, true
	}
	if start.After(oldStart) {
		return true, true
	}
	return false, false
}

func (h *decisionHistory) record(advice AdviceResult, snapshot smartexternal.Snapshot) []DecisionRecord {
	if snapshot.Mode != "apply" {
		*h = decisionHistory{}
		return nil
	}
	rows := map[string]AdviceRow{}
	accepted := map[string]bool{}
	for _, e := range snapshot.Entries {
		accepted[e.ID] = true
	}
	for _, row := range advice.decisionRows() {
		if row.Identity == snapshot.Identity {
			rows[row.ID] = row
		}
	}
	current := map[string]AdviceRow{}
	for id, row := range rows {
		current[id] = row
	}
	previous := *h
	if previous.identity != snapshot.Identity || previous.revision != snapshot.BaseRevision {
		previous.rows = nil
	}
	for id, old := range previous.rows {
		if _, ok := rows[id]; !ok {
			old.Points, old.Comparisons, old.Comparison, old.Bandwidth, old.Eligibility = 0, nil, nil, nil, "not_in_snapshot"
			rows[id] = old
		}
	}
	keys := make([]string, 0, len(rows))
	for id := range rows {
		keys = append(keys, id)
	}
	sort.Strings(keys)
	var records []DecisionRecord
	withoutComparisons := 0
	for _, id := range keys {
		row := rows[id]
		old, present := previous.rows[id]
		// No four-sample comparison exists for these neutral entries. Logging
		// them every poll dominated real archive volume without adding proof.
		// Still record the transition out of a previously observed comparison.
		if row.Bandwidth == nil && len(row.Comparisons) == 0 && (!present || old.Bandwidth == nil && len(old.Comparisons) == 0) {
			withoutComparisons++
			continue
		}
		change := decisionChange(old, present, previous, row, snapshot.AsOf)
		if advice.ScoringModel == bandwidthModel {
			reason := "no_qualified_bandwidth_evidence"
			if row.Bandwidth != nil {
				reason = "qualified_bandwidth_delivery"
				if row.Points == 0 {
					reason = "below_publication_floor"
				}
			}
			change.Reasons = append(change.Reasons, reason)
		}
		partCount := max(1, len(row.Comparisons))
		for i := 0; i < partCount; i++ {
			r := DecisionRecord{SchemaVersion: 1, ScoringModel: advice.ScoringModel, Bandwidth: row.Bandwidth, DecisionID: digest([]any{snapshot.Identity, snapshot.Revision, id}),
				At: snapshot.AsOf, Identity: snapshot.Identity, Revision: snapshot.Revision, Mode: snapshot.Mode,
				EntryID: id, EndpointID: row.EndpointID, EvidenceOrigin: row.EvidenceOrigin, SourceIP: row.SourceIP, Service: row.Service, ServiceMapSHA256: row.ServiceMapSHA256,
				Network: row.Network, AddressFamily: row.AddressFamily, Chains: row.Chains, Hosts: row.Hosts,
				Eligibility: row.Eligibility, Points: row.Points, EvidenceAt: row.EvidenceAt, ExpiresAt: row.ExpiresAt,
				InSnapshot: accepted[id],
				PartIndex:  i, PartCount: partCount, Change: change}
			if i < len(row.Comparisons) {
				c := row.Comparisons[i]
				r.Comparison = &c
			}
			records = append(records, r)
		}
	}
	*h = decisionHistory{at: snapshot.AsOf, identity: snapshot.Identity, revision: snapshot.Revision, rows: current, withoutComparisons: withoutComparisons}
	return records
}

func parseDecision(raw string, received time.Time, source string) (*Event, error) {
	var r DecisionRecord
	if err := json.Unmarshal([]byte(raw), &r); err != nil {
		return nil, err
	}
	if r.SchemaVersion != 1 || r.At.IsZero() || r.RuntimeID == "" || r.ConfigurationID == "" || r.EntryID == "" ||
		(r.EndpointID != "" && !smartexternal.ValidEndpointID(r.EndpointID)) ||
		r.PartCount <= 0 || r.PartIndex < 0 || r.PartIndex >= r.PartCount || r.DecisionID == "" ||
		math.IsNaN(r.Points) || math.IsInf(r.Points, 0) {
		return nil, errors.New("invalid local reward decision record")
	}
	e, err := finish(Event{SchemaVersion: 1, Event: "reward_decision", At: r.At, RuntimeID: r.RuntimeID,
		ConfigurationID: r.ConfigurationID, CoreVersion: r.CoreVersion, SourceIP: r.SourceIP, Network: r.Network,
		AddressFamily: r.AddressFamily, Decision: &r, Target: r.Service}, received, source)
	if err != nil {
		return nil, err
	}
	if len(r.Chains) > 0 {
		e.Node = r.Chains[0]
	}
	if len(r.Chains) > 1 {
		e.Group = r.Chains[1]
	}
	e.ID = digest([]any{r.DecisionID, r.PartIndex})
	return &e, nil
}

func decisionKey(identity smartexternal.Identity, revision uint64, entryID string) string {
	return digest([]any{identity, revision, entryID})
}

// Only parts with identical headers form one complete decision. Old receipts
// without local audit records stay explicitly unknown.
func assembleDecisions(records []DecisionRecord) ([]RewardDecision, int) {
	groups := map[string]map[int]DecisionRecord{}
	conflicts := map[string]bool{}
	for _, r := range records {
		key := r.DecisionID
		if groups[key] == nil {
			groups[key] = map[int]DecisionRecord{}
		}
		if prior, ok := groups[key][r.PartIndex]; ok && !reflect.DeepEqual(prior, r) {
			conflicts[key] = true
		}
		groups[key][r.PartIndex] = r
	}
	var out []RewardDecision
	missing := 0
	for id, parts := range groups {
		first, ok := parts[0]
		if conflicts[id] || !ok || len(parts) != first.PartCount {
			missing++
			continue
		}
		d := RewardDecision{DecisionRecord: first}
		d.Comparison = nil
		valid := true
		for i := 0; i < first.PartCount; i++ {
			r, ok := parts[i]
			if !ok {
				valid = false
				break
			}
			c := r.Comparison
			r.Comparison, r.PartIndex = nil, 0
			header := first
			header.Comparison, header.PartIndex = nil, 0
			if !reflect.DeepEqual(r, header) {
				valid = false
				break
			}
			if c != nil {
				d.Comparisons = append(d.Comparisons, *c)
			}
		}
		if !valid {
			missing++
			continue
		}
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].At.Equal(out[j].At) {
			return out[i].At.Before(out[j].At)
		}
		return out[i].DecisionID < out[j].DecisionID
	})
	return out, missing
}

type RewardDecision struct {
	DecisionRecord
	Comparisons []RelativeComparison `json:"comparisons"`
}

func decisionMessage(r DecisionRecord) (string, error) {
	b, err := json.Marshal(r)
	return DecisionPrefix + strings.TrimSpace(string(b)), err
}
