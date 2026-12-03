package capability

import (
	"sort"
	"strings"
	"time"
)

const ChatGPTProbeTimingsEnv = "LOCALCLASH_CHATGPT_PROBE_TIMINGS"

const YouTubeProbeTimingEvent = "youtube_probe_timing"

// MediaProbeStep contains only safe diagnostics, never media URLs or response data.
type MediaProbeStep struct {
	Stage          string  `json:"stage"`
	DurationMS     int64   `json:"duration_ms"`
	Outcome        string  `json:"outcome"`
	HTTPStatus     int     `json:"http_status,omitempty"`
	Bytes          int64   `json:"bytes,omitempty"`
	ThroughputMbps float64 `json:"throughput_mbps,omitempty"`
	Error          string  `json:"error,omitempty"`
	Reason         string  `json:"reason,omitempty"`
}

type YouTubeProbeTiming struct {
	Event     string         `json:"event"`
	At        time.Time      `json:"at"`
	Candidate string         `json:"candidate"`
	Step      MediaProbeStep `json:"step"`
}

const (
	PhaseBootstrap     = "bootstrap"
	PhaseQualification = "qualification"
)

type BulkQuality struct {
	Sampling           *PoolSamplingQuality `json:"sampling,omitempty"`
	TTFB               TTFBLatencySummary   `json:"ttfb"`
	YouTube            YouTubeProbeSummary  `json:"youtube"`
	HTTPSAttempts      int                  `json:"https_attempts"`
	HTTPTimeouts       int                  `json:"http_timeouts"`
	TransportErrors    int                  `json:"transport_errors"`
	MediaProbed        int                  `json:"media_probed"`
	MediaUnprobed      int                  `json:"media_unprobed"`
	MediaExploredCount int                  `json:"media_explored_count"`
	HTTPDurationMS     int64                `json:"http_duration_ms"`
	MediaDurationMS    int64                `json:"media_duration_ms"`
	HistoryMatches     int                  `json:"history_matches"`
	ExploredCount      int                  `json:"explored_count"`
	// Distinct definition/dialer fingerprints with reused local egress-only data.
	EgressHistoryReused int  `json:"egress_history_reused"`
	BelowTarget         int  `json:"below_target"`
	ResolveFailures     int  `json:"resolve_failures"`
	RangeFailures       int  `json:"range_failures"`
	Measured            int  `json:"measured"`
	Reserves            int  `json:"reserves"`
	UsedAllFallback     bool `json:"used_all_fallback,omitempty"`
}

type PublicationAction string

const (
	Publish      PublicationAction = "publish"
	KeepPrevious PublicationAction = "keep_previous"
)

type SelectionStage struct {
	ID             string `json:"id"`
	QualifiedCount int    `json:"qualified_count"`
}

type SelectionDecision struct {
	Stage          string            `json:"stage"`
	Minimum        int               `json:"minimum"`
	QualifiedCount int               `json:"qualified_count"`
	SelectedCount  int               `json:"selected_count"`
	FallbackCount  int               `json:"fallback_count"`
	Reason         string            `json:"reason,omitempty"`
	Action         PublicationAction `json:"action"`
	Stages         []SelectionStage  `json:"stages"`
}

// GeoIPOrder describes predictions for distinct probe candidates, not measured
// egress countries or a qualification verdict.
type GeoIPOrder struct {
	Countries       []string       `json:"countries"`
	PredictedCounts map[string]int `json:"predicted_counts"`
	NameHintCounts  map[string]int `json:"name_hint_counts,omitempty"`
}

type Result struct {
	Phase               string            `json:"phase,omitempty"`
	BulkQuality         *BulkQuality      `json:"youtube_bulk,omitempty"`
	BulkTiers           map[string]string `json:"-"`
	Profile             string            `json:"profile"`
	SnapshotPath        string            `json:"snapshot_path"`
	Candidates          int               `json:"candidates"`
	Probed              int               `json:"probed"`
	PrioritizedCount    int               `json:"prioritized_count,omitempty"`
	UnprobedCount       int               `json:"unprobed_count,omitempty"`
	CanceledCount       int               `json:"canceled_count,omitempty"`
	DeduplicatedCount   int               `json:"deduplicated_count,omitempty"`
	HelperExcludedCount int               `json:"helper_excluded_count,omitempty"`
	ReusedProbeCount    int               `json:"reused_probe_count,omitempty"`
	GeoIPOrder          *GeoIPOrder       `json:"geoip_order,omitempty"`
	// Qualified is the admitted membership for wire compatibility. Selection and
	// ObservedQualifiedCount distinguish policy admission from probe evidence.
	Qualified              []string           `json:"qualified"`
	StatsigCountries       map[string]string  `json:"-"`
	QualifiedCount         int                `json:"qualified_count"`
	ObservedQualifiedCount int                `json:"observed_qualified_count"`
	RetainedCount          int                `json:"retained_count"`
	UnavailableCount       int                `json:"unavailable_count"`
	DurationMS             int64              `json:"duration_ms"`
	AutoQuality            *AutoQuality       `json:"auto_quality,omitempty"`
	SMTPQuality            *SMTPQuality       `json:"smtp_quality,omitempty"`
	Selection              *SelectionDecision `json:"selection,omitempty"`
	// ChatGPTStreaming counts distinct tested exits. Its per-check counters count attempts.
	ChatGPTStreaming *EnhancedProbeSummary `json:"chatgpt_streaming,omitempty"`
	// DiscardedEmpty marks an empty enhanced ChatGPT result skipped at publication.
	DiscardedEmpty bool `json:"discarded_empty,omitempty"`
}

type SMTPQuality struct {
	Probed          int  `json:"probed"`
	Passed          int  `json:"passed"`
	UsedAllFallback bool `json:"used_all_fallback,omitempty"`
}

// ShouldPublish also accepts results produced by older workers.
func (result Result) ShouldPublish() bool {
	return !result.DiscardedEmpty && (result.Selection == nil || result.Selection.Action != KeepPrevious)
}

type AutoQuality struct {
	Sampling            *AutoSamplingQuality  `json:"sampling,omitempty"`
	FirstQualified      DoHLatencySummary     `json:"first_qualified"`
	Selected            DoHLatencySummary     `json:"selected"`
	TTFB                *AutoTTFBQuality      `json:"ttfb,omitempty"`
	ExploredCount       int                   `json:"explored_count"`
	YouTube             YouTubeProbeSummary   `json:"youtube"`
	Enhanced            *EnhancedProbeSummary `json:"enhanced,omitempty"`
	FillDurationMS      int64                 `json:"fill_duration_ms,omitempty"`
	DrainedCount        int                   `json:"drained_count"`
	HistoryMatches      int                   `json:"history_matches,omitempty"`
	HistoryWarning      string                `json:"history_warning,omitempty"`
	BasicQualifiedCount int                   `json:"basic_qualified_count"`
	// These flags record each fallback tier taken by this round's automatic pool.
	UsedBasicFallback bool `json:"used_basic_fallback,omitempty"`
	UsedAllFallback   bool `json:"used_all_fallback,omitempty"`
	// Nil means the running core does not provide live YouTube degradation data.
	VideoDegradedSkipped *int `json:"youtube_degraded_skipped,omitempty"`
}

// PoolSamplingQuality separates geography acquisition from fresh qualification.
// Neither cached geography nor previous latency is evidence of current admission.
type PoolSamplingQuality struct {
	Strategy                string                `json:"strategy"`
	Universe                int                   `json:"universe"`
	MinimumProbes           int                   `json:"minimum_probes"`
	AvailableCandidates     int                   `json:"available_candidates"`
	OriginCountry           string                `json:"origin_country"`
	OriginSource            string                `json:"origin_source,omitempty"`
	OriginEndpoint          string                `json:"origin_endpoint,omitempty"`
	OriginAddressFamily     string                `json:"origin_address_family,omitempty"`
	OriginProbes            []OriginProbeEvidence `json:"origin_probes,omitempty"`
	GeoModel                string                `json:"geo_model"`
	LocatedEgresses         int                   `json:"located_egresses"`
	EgressDiscoveryProbed   int                   `json:"egress_discovery_probed"`
	EgressDiscoveryFailed   int                   `json:"egress_discovery_failed"`
	GeographyDurationMS     int64                 `json:"geography_duration_ms"`
	QualificationDurationMS int64                 `json:"qualification_duration_ms"`
	Probes                  []PoolProbeEvidence   `json:"probes"`
}

// Keep the automatic pool's existing Go interface and JSON contract.
type AutoSamplingQuality = PoolSamplingQuality
type AutoProbeEvidence = PoolProbeEvidence

type OriginProbeEvidence struct {
	Server     string `json:"server"`
	DurationMS int64  `json:"duration_ms"`
	Error      string `json:"error,omitempty"`
	Selected   bool   `json:"selected,omitempty"`
	Canceled   bool   `json:"canceled,omitempty"`
}

type PoolProbeEvidence struct {
	Name             string           `json:"name"`
	Position         int              `json:"position"`
	Exploration      bool             `json:"exploration"`
	Country          string           `json:"country,omitempty"`
	DistanceKM       *float64         `json:"distance_km,omitempty"`
	Qualified        bool             `json:"qualified"`
	BasicQualified   bool             `json:"basic_qualified"`
	WorstTTFBNS      int64            `json:"worst_ttfb_ns"`
	ThroughputMbps   *float64         `json:"throughput_mbps,omitempty"`
	ThroughputTier   string           `json:"throughput_tier,omitempty"`
	MediaStage       string           `json:"media_stage,omitempty"`
	MediaExploration bool             `json:"media_exploration,omitempty"`
	MediaSteps       []MediaProbeStep `json:"media_steps,omitempty"`
}

// AutoTTFBQuality compares admission rankings over the same qualified probes.
// Attempts and timeouts count all Cloudflare/YouTube requests, including exits
// that failed qualification. They do not measure application traffic.
type AutoTTFBQuality struct {
	Attempts        int                `json:"attempts"`
	Timeouts        int                `json:"timeouts"`
	TransportErrors int                `json:"transport_errors"`
	DoHSelected     TTFBLatencySummary `json:"doh_selected"`
	Selected        TTFBLatencySummary `json:"selected"`
}

// TTFBLatencySummary uses the slower of each exit's two HTTPS first-byte times.
// Missing observations are excluded and remain visible through the sample count.
type TTFBLatencySummary struct {
	Samples int   `json:"samples"`
	P50MS   int64 `json:"p50_ms"`
	P90MS   int64 `json:"p90_ms"`
	MaxMS   int64 `json:"max_ms"`
}

type YouTubeProbeSummary struct {
	Probed int `json:"probed"`
	Passed int `json:"passed"`
}

type NetworkProbeSummary struct {
	Probed int `json:"probed"`
	Passed int `json:"passed"`
}

type EnhancedProbeSummary struct {
	Probed int                            `json:"probed"`
	Passed int                            `json:"passed"`
	Checks map[string]NetworkProbeSummary `json:"checks"`
}

// DoHLatencySummary describes each exit's slowest successful DoH query.
type DoHLatencySummary struct {
	P50MS int64 `json:"p50_ms"`
	P90MS int64 `json:"p90_ms"`
	MaxMS int64 `json:"max_ms"`
}

func QualifiedByProfile(result Result) map[string][]string {
	return map[string][]string{result.Profile: append([]string{}, result.Qualified...)}
}

func Profiles(configured []string) []string {
	seen := map[string]bool{}
	for _, profile := range configured {
		profile = strings.TrimSpace(profile)
		if profile != "" {
			seen[profile] = true
		}
	}
	out := make([]string, 0, len(seen))
	for profile := range seen {
		out = append(out, profile)
	}
	sort.Strings(out)
	return out
}
