package capability

import (
	"encoding/json"
	"sort"
	"strings"
)

const ChatGPTProbeTimingsEnv = "LOCALCLASH_CHATGPT_PROBE_TIMINGS"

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
	CommunicationTest   json.RawMessage `json:"communication_test,omitempty"`
	Profile             string          `json:"profile"`
	SnapshotPath        string          `json:"snapshot_path"`
	Candidates          int             `json:"candidates"`
	Probed              int             `json:"probed"`
	PrioritizedCount    int             `json:"prioritized_count,omitempty"`
	UnprobedCount       int             `json:"unprobed_count,omitempty"`
	CanceledCount       int             `json:"canceled_count,omitempty"`
	DeduplicatedCount   int             `json:"deduplicated_count,omitempty"`
	HelperExcludedCount int             `json:"helper_excluded_count,omitempty"`
	ReusedProbeCount    int             `json:"reused_probe_count,omitempty"`
	GeoIPOrder          *GeoIPOrder     `json:"geoip_order,omitempty"`
	// Qualified is the admitted membership for wire compatibility. Selection and
	// ObservedQualifiedCount distinguish policy admission from probe evidence.
	Qualified              []string           `json:"qualified"`
	StatsigCountries       map[string]string  `json:"-"`
	QualifiedCount         int                `json:"qualified_count"`
	ObservedQualifiedCount int                `json:"observed_qualified_count"`
	RetainedCount          int                `json:"retained_count"`
	UnavailableCount       int                `json:"unavailable_count"`
	DurationMS             int64              `json:"duration_ms"`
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

type NetworkProbeSummary struct {
	Probed int `json:"probed"`
	Passed int `json:"passed"`
}

type EnhancedProbeSummary struct {
	Probed int                            `json:"probed"`
	Passed int                            `json:"passed"`
	Checks map[string]NetworkProbeSummary `json:"checks"`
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
