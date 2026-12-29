// Package smartexternal defines the versioned external Smart reward contracts.
package smartexternal

import (
	"encoding/hex"
	"math"
	"slices"
	"strings"
	"time"
)

const SchemaVersion = 1
const Model = "positive_bandwidth_v2"
const RelativeModel = "relative_bandwidth_v1"
const HalfLife = 20 * time.Minute
const Lifetime = 33 * time.Minute
const Path = "/smart/external-rewards"

// A syntactically valid ID is only used when the controller advertises support.
func ValidEndpointID(id string) bool {
	if len(id) != 64 || strings.ToLower(id) != id {
		return false
	}
	_, err := hex.DecodeString(id)
	return err == nil
}

type Identity struct {
	RuntimeID       string `json:"runtime_id"`
	ConfigurationID string `json:"configuration_id"`
	CoreVersion     string `json:"core_version"`
}

type Entry struct {
	EndpointID       string    `json:"endpoint_id,omitempty"`
	ProofID          string    `json:"bandwidth_proof_id,omitempty"`
	EvidenceKind     string    `json:"evidence_kind,omitempty"`
	ConfirmationFlow uint64    `json:"confirmation_flow,omitempty"`
	ID               string    `json:"id"`
	SourceIP         string    `json:"source_ip"`
	Service          string    `json:"service"`
	ServiceMapSHA256 string    `json:"service_map_sha256,omitempty"`
	Network          string    `json:"network"`
	AddressFamily    string    `json:"address_family"`
	Chains           []string  `json:"chains"`
	Hosts            []string  `json:"hosts"`
	Points           float64   `json:"points_as_of"`
	RawPoints        float64   `json:"raw_points"`
	BurstRate        float64   `json:"burst_mb_per_second"`
	SustainedRate    *float64  `json:"sustained_mb_per_second"`
	EvidenceStart    time.Time `json:"evidence_start"`
	EvidenceAt       time.Time `json:"evidence_at"`
	ExpiresAt        time.Time `json:"expires_at"`
	EventIDs         []string  `json:"event_ids"`
}

type Revocation struct {
	EndpointID    string    `json:"endpoint_id,omitempty"`
	SourceIP      string    `json:"source_ip"`
	AddressFamily string    `json:"address_family"`
	Destination   string    `json:"destination"`
	Network       string    `json:"network"`
	Group         string    `json:"group"`
	Node          string    `json:"node"`
	At            time.Time `json:"at"`
	Until         time.Time `json:"until"`
	Reason        string    `json:"reason"`
	FlowID        string    `json:"flow_id,omitempty"`
}

type Snapshot struct {
	EndpointMode  bool   `json:"endpoint_mode,omitempty"`
	SchemaVersion int    `json:"schema_version"`
	Model         string `json:"model"`
	Mode          string `json:"mode"`
	Identity
	Revision      uint64         `json:"revision"`
	BaseRevision  uint64         `json:"base_revision"`
	AsOf          time.Time      `json:"as_of"`
	Entries       []Entry        `json:"entries"`
	RequestPolicy *RequestPolicy `json:"request_policy,omitempty"`
}

type EvaluatedEntry struct {
	Entry
	EffectivePoints float64 `json:"effective_points"`
	Eligibility     string  `json:"eligibility"`
}

type Status struct {
	SupportsEndpointID    bool   `json:"supports_endpoint_id,omitempty"`
	SupportsProofID       bool   `json:"supports_bandwidth_proof_id,omitempty"`
	SupportsEvidenceScope bool   `json:"supports_evidence_scope,omitempty"`
	SnapshotMode          string `json:"snapshot_mode,omitempty"`
	SchemaVersion         int    `json:"schema_version"`
	Model                 string `json:"model"`
	Mode                  string `json:"mode"`
	Applied               bool   `json:"applied"`
	Identity
	Revision              uint64           `json:"revision"`
	AsOf                  time.Time        `json:"as_of"`
	EvaluatedAt           time.Time        `json:"evaluated_at"`
	Entries               []EvaluatedEntry `json:"entries"`
	Revocations           []Revocation     `json:"revocations"`
	SupportedModels       []string         `json:"supported_models,omitempty"`
	ObservedMatches       uint64           `json:"observed_matches"`
	SupportsRequestPolicy bool             `json:"supports_request_policy,omitempty"`
	RequestPolicyVersion  string           `json:"request_policy_version,omitempty"`
}

func Effective(e Entry, asOf, now time.Time) float64 {
	if now.Before(asOf) || !now.Before(e.ExpiresAt) {
		return 0
	}
	return e.Points * math.Exp2(-now.Sub(asOf).Seconds()/HalfLife.Seconds())
}

// Invalidated matches only an exact known request scope. Earlier proof cannot
// regain its bonus merely because a hold elapsed or a late reply arrived.
func Invalidated(e Entry, r Revocation, now time.Time) bool {
	sameExit := slices.Contains(e.Chains, r.Node) && slices.Contains(e.Chains, r.Group)
	if e.EndpointID != "" || r.EndpointID != "" {
		sameExit = e.EndpointID == r.EndpointID
	}
	return sameExit && e.SourceIP == r.SourceIP && e.Network == r.Network && e.AddressFamily == r.AddressFamily && slices.Contains(e.Hosts, r.Destination) && (e.EvidenceStart.Before(r.At) || now.Before(r.Until))
}

// PreferredEvidence describes the original preference, even if another
// exit won the dial. Never attach source IPs or evidence hosts to a receipt.
type PreferredEvidence struct {
	Reuse           *ProofReuse `json:"reuse,omitempty"`
	EntryID         string      `json:"entry_id"`
	Kind            string      `json:"kind"`
	SameSource      bool        `json:"same_source"`
	SameHost        bool        `json:"same_host"`
	ScopeFactor     float64     `json:"scope_factor"`
	EffectivePoints float64     `json:"effective_points"`
}

// ProofReuse counts delivered ordinary preferences in the preceding 30s.
// DestinationUses also requires the same source, purpose and destination.
type ProofReuse struct {
	ProofID         string  `json:"proof_id"`
	Uses            int     `json:"prior_uses_30s"`
	DestinationUses int     `json:"prior_destination_uses_30s"`
	Factor          float64 `json:"factor"`
}

// RankWeights compares the same eligible policy tier before dialing. Ranks
// are one-based, with the original order breaking ties in both rankings.
type RankWeights struct {
	Candidates              int                `json:"candidates"`
	NativeFirst             float64            `json:"native_first_weight"`
	NativeSecond            *float64           `json:"native_second_weight,omitempty"`
	NativeLead              *float64           `json:"native_lead,omitempty"`
	NativeFirstScore        float64            `json:"native_first_score"`
	WeightedFirstNative     float64            `json:"weighted_first_native_weight"`
	NativeGap               float64            `json:"native_gap"`
	WeightedFirstScore      float64            `json:"weighted_first_score"`
	WeightedFirstNativeRank int                `json:"weighted_first_native_rank"`
	NativeFirstWeightedRank int                `json:"native_first_weighted_rank"`
	BeforeRepeatFirst       string             `json:"before_repeat_first"`
	BeforeRepeatNative      float64            `json:"before_repeat_native_weight"`
	BeforeRepeatScore       float64            `json:"before_repeat_score"`
	DisplacedEvidence       *PreferredEvidence `json:"displaced_evidence,omitempty"`
}

// TCPTrialWait describes the schedule chosen before dialing, not the
// measured time at which a fallback started.
type TCPTrialWait struct {
	// Original half budget, present only for primary 1200–1250 ms trials.
	BaselineMS  int64 `json:"baseline_ms,omitempty"`
	Samples     int   `json:"samples"`
	RaceLosses  int   `json:"race_losses"`
	Recheck     bool  `json:"recheck"`
	CapMS       int64 `json:"cap_ms"`
	HeadStartMS int64 `json:"head_start_ms"`
}

// SelectionComparison describes one decision using the candidates and cache
// already inspected for this request. Rankings are pre-dial preferences.
type SelectionComparison struct {
	Weights *RankWeights  `json:"weights,omitempty"`
	TCPWait *TCPTrialWait `json:"tcp_trial_wait,omitempty"`
	// UDPPreferredID is the first choice after deprioritization.
	UDPFirstBeforeID  string             `json:"udp_first_before_id,omitempty"`
	UDPPreferredID    string             `json:"udp_preferred_id,omitempty"`
	UDPWinnerID       string             `json:"udp_winner_id,omitempty"`
	UDPDeprioritized  int                `json:"udp_deprioritized,omitempty"`
	PreferredEvidence *PreferredEvidence `json:"preferred_evidence,omitempty"`
	// Optional on older cores. Zero is a measured sub-millisecond interval.
	FallbackReason     string `json:"fallback_reason,omitempty"`
	PreferredAttemptMS *int64 `json:"preferred_attempt_ms,omitempty"`
	FallbackElapsedMS  *int64 `json:"fallback_elapsed_ms,omitempty"`
	SelectionElapsedMS *int64 `json:"selection_elapsed_ms,omitempty"`

	Trial                  bool   `json:"trial"`
	CacheState             string `json:"cache_state"`
	CachedNode             string `json:"cached_node,omitempty"`
	CacheScopeAdvanced     bool   `json:"cache_scope_advanced"`
	UnweightedFirst        string `json:"unweighted_first"`
	FullRewardFirst        string `json:"full_reward_first,omitempty"`
	WeightedFirst          string `json:"weighted_first"`
	RankChanged            bool   `json:"rank_changed"`
	PreferredNode          string `json:"preferred_node"`
	NativePreferenceChange string `json:"native_preference_change"`
}
