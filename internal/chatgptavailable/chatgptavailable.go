package chatgptavailable

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"localclash/internal/capability"
	"localclash/internal/proxyprobe"
)

const (
	ProfileID                   = "openai.chatgpt.oauth_statsig.v1"
	SnapshotVersion             = 9
	ConsecutiveFailureThreshold = 1
)

type Candidate struct {
	Name        string
	Fingerprint string
	Proxy       map[string]any
	Definitions []map[string]any
}

type Observation struct {
	Reused               bool                `json:"-"`
	Fingerprint          string              `json:"fingerprint"`
	Available            bool                `json:"available"`
	ServiceRejected      bool                `json:"service_rejected,omitempty"`
	Duration             time.Duration       `json:"-"`
	OAuthAttempts        int                 `json:"oauth_attempts"`
	OAuthAdmissionStatus string              `json:"oauth_admission_status,omitempty"`
	OAuthHTTPStatus      int                 `json:"oauth_http_status,omitempty"`
	OAuthErrorCode       string              `json:"oauth_error_code,omitempty"`
	OAuthResponseBytes   int64               `json:"oauth_response_bytes,omitempty"`
	OAuthError           string              `json:"oauth_error,omitempty"`
	StatsigAttempts      int                 `json:"statsig_attempts"`
	StatsigStatus        string              `json:"statsig_status,omitempty"`
	StatsigHTTPStatus    int                 `json:"statsig_http_status,omitempty"`
	StatsigErrorCode     string              `json:"statsig_error_code,omitempty"`
	StatsigCountry       string              `json:"statsig_country,omitempty"`
	ContentEncoding      string              `json:"content_encoding,omitempty"`
	CompressedBytes      int64               `json:"compressed_bytes,omitempty"`
	DecompressedBytes    int64               `json:"decompressed_bytes,omitempty"`
	StatsigError         string              `json:"statsig_error,omitempty"`
	IPVerification       *IPVerification     `json:"ip_verification,omitempty"`
	Streaming            *streamVerification `json:"streaming,omitempty"`
}

type Prober interface {
	// A positive limit permits a partial result once that many distinct
	// candidates are available. Zero requests observations for every candidate.
	Probe(context.Context, []Candidate, int) ([]Observation, error)
}

type NodeState struct {
	Name                 string              `json:"name"`
	Available            bool                `json:"available"`
	ObservedAvailable    bool                `json:"observed_available"`
	ServiceRejected      bool                `json:"service_rejected,omitempty"`
	ConsecutiveFailures  int                 `json:"consecutive_failures"`
	OAuthAttempts        int                 `json:"oauth_attempts"`
	OAuthAdmissionStatus string              `json:"oauth_admission_status,omitempty"`
	OAuthHTTPStatus      int                 `json:"oauth_http_status,omitempty"`
	OAuthErrorCode       string              `json:"oauth_error_code,omitempty"`
	OAuthResponseBytes   int64               `json:"oauth_response_bytes,omitempty"`
	OAuthError           string              `json:"oauth_error,omitempty"`
	StatsigAttempts      int                 `json:"statsig_attempts"`
	StatsigStatus        string              `json:"statsig_status,omitempty"`
	StatsigHTTPStatus    int                 `json:"statsig_http_status,omitempty"`
	StatsigErrorCode     string              `json:"statsig_error_code,omitempty"`
	StatsigCountry       string              `json:"statsig_country,omitempty"`
	ContentEncoding      string              `json:"content_encoding,omitempty"`
	CompressedBytes      int64               `json:"compressed_bytes,omitempty"`
	DecompressedBytes    int64               `json:"decompressed_bytes,omitempty"`
	StatsigError         string              `json:"statsig_error,omitempty"`
	IPVerification       *IPVerification     `json:"ip_verification,omitempty"`
	Streaming            *streamVerification `json:"streaming,omitempty"`
	CheckedAt            string              `json:"checked_at"`
	LastAvailableAt      string              `json:"last_available_at,omitempty"`
	DurationMS           int64               `json:"duration_ms"`
}

type Snapshot struct {
	Version   int                  `json:"version"`
	Profile   string               `json:"profile"`
	UpdatedAt string               `json:"updated_at"`
	Qualified []string             `json:"qualified"`
	Nodes     map[string]NodeState `json:"nodes"`
}

type Result = capability.Result

type Options struct {
	SnapshotPath         string
	PreviousSnapshotPath string
	VerifyStreaming      bool
	QualifiedLimit       int
	GeoIPPath            string
	CountryOrder         []string
	Now                  func() time.Time
}

func Rebuild(ctx context.Context, proxies []map[string]any, prober Prober, opts Options) (Result, error) {
	started := time.Now()
	if prober == nil {
		return Result{}, errors.New("ChatGPT capability prober is required")
	}
	if strings.TrimSpace(opts.SnapshotPath) == "" {
		return Result{}, errors.New("ChatGPT capability snapshot path is required")
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}

	candidates, byFingerprint, err := buildCandidates(proxies)
	if err != nil {
		return Result{}, err
	}
	if len(candidates) == 0 {
		return Result{}, errors.New("ChatGPT capability qualification requires at least one subscription proxy")
	}
	var geoOrder *capability.GeoIPOrder
	if len(opts.CountryOrder) > 0 {
		geoOrder, err = orderCandidatesByGeoIP(candidates, opts.GeoIPPath, opts.CountryOrder)
		if err != nil {
			return Result{}, fmt.Errorf("order ChatGPT candidates by GeoIP: %w", err)
		}
	}

	previousPath := strings.TrimSpace(opts.PreviousSnapshotPath)
	if previousPath == "" {
		previousPath = opts.SnapshotPath
	}
	previous, _, err := readSnapshot(previousPath)
	if err != nil {
		return Result{}, err
	}
	observations, err := prober.Probe(ctx, candidates, opts.QualifiedLimit)
	if err != nil {
		return Result{}, fmt.Errorf("probe ChatGPT capability: %w", err)
	}
	if len(observations) > len(candidates) {
		return Result{}, fmt.Errorf("probe ChatGPT capability returned %d observations for %d candidates", len(observations), len(candidates))
	}

	observed := make(map[string]Observation, len(observations))
	available, reused := 0, 0
	for _, observation := range observations {
		if _, ok := byFingerprint[observation.Fingerprint]; !ok {
			return Result{}, fmt.Errorf("probe ChatGPT capability returned unknown fingerprint %q", observation.Fingerprint)
		}
		if _, duplicate := observed[observation.Fingerprint]; duplicate {
			return Result{}, fmt.Errorf("probe ChatGPT capability returned duplicate fingerprint %q", observation.Fingerprint)
		}
		observed[observation.Fingerprint] = observation
		if observation.Reused {
			reused++
		}
		if observation.Available {
			available++
		}
	}
	if len(observations) < len(candidates) && (opts.QualifiedLimit <= 0 || available < opts.QualifiedLimit) {
		return Result{}, fmt.Errorf("probe ChatGPT capability returned %d observations for %d candidates before filling the qualified pool", len(observations), len(candidates))
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	orderCandidatesByObservedCountry(candidates, observed, opts.CountryOrder)

	now := opts.Now().UTC()
	snapshot := Snapshot{
		Version:   SnapshotVersion,
		Profile:   ProfileID,
		UpdatedAt: now.Format(time.RFC3339Nano),
		Nodes:     make(map[string]NodeState, len(candidates)),
	}
	qualifiedSet := map[string]bool{}
	statsigCountries := make(map[string]string)
	observedQualifiedSet := map[string]bool{}
	retainedSet := map[string]bool{}
	streaming := newStreamingSummary(opts.VerifyStreaming)
	unprobedNames := 0
	for _, candidate := range candidates {
		observation, ok := observed[candidate.Fingerprint]
		if !ok {
			unprobedNames += len(byFingerprint[candidate.Fingerprint])
			continue
		}
		if observation.Streaming != nil && streaming != nil {
			observation.Streaming.record(streaming)
		}
		previousState := previous.Nodes[candidate.Fingerprint]
		state := NodeState{
			Name:                 candidate.Name,
			Available:            observation.Available,
			ObservedAvailable:    observation.Available,
			ServiceRejected:      observation.ServiceRejected,
			OAuthAttempts:        observation.OAuthAttempts,
			OAuthAdmissionStatus: observation.OAuthAdmissionStatus,
			OAuthHTTPStatus:      observation.OAuthHTTPStatus,
			OAuthErrorCode:       observation.OAuthErrorCode,
			OAuthResponseBytes:   observation.OAuthResponseBytes,
			OAuthError:           observation.OAuthError,
			StatsigAttempts:      observation.StatsigAttempts,
			StatsigStatus:        observation.StatsigStatus,
			StatsigHTTPStatus:    observation.StatsigHTTPStatus,
			StatsigErrorCode:     observation.StatsigErrorCode,
			StatsigCountry:       observation.StatsigCountry,
			ContentEncoding:      observation.ContentEncoding,
			CompressedBytes:      observation.CompressedBytes,
			DecompressedBytes:    observation.DecompressedBytes,
			StatsigError:         observation.StatsigError,
			IPVerification:       observation.IPVerification,
			Streaming:            observation.Streaming,
			CheckedAt:            now.Format(time.RFC3339Nano),
			DurationMS:           observation.Duration.Milliseconds(),
		}
		if observation.Available {
			state.LastAvailableAt = now.Format(time.RFC3339Nano)
			for _, name := range byFingerprint[candidate.Fingerprint] {
				observedQualifiedSet[name] = true
			}
		} else {
			state.ConsecutiveFailures = previousState.ConsecutiveFailures + 1
			state.LastAvailableAt = previousState.LastAvailableAt
			if state.LastAvailableAt == "" && previousState.Available {
				state.LastAvailableAt = previousState.CheckedAt
			}
			if !observation.ServiceRejected && previousState.Available && state.ConsecutiveFailures < ConsecutiveFailureThreshold {
				state.Available = true
				for _, name := range byFingerprint[candidate.Fingerprint] {
					retainedSet[name] = true
				}
			}
		}
		snapshot.Nodes[candidate.Fingerprint] = state
		if state.Available {
			for _, name := range byFingerprint[candidate.Fingerprint] {
				qualifiedSet[name] = true
				if state.StatsigCountry != "" {
					statsigCountries[name] = state.StatsigCountry
				}
			}
		}
	}

	qualified := make([]string, 0, len(qualifiedSet))
	if opts.QualifiedLimit > 0 {
		// Keep distinct tested exits ahead of aliases when the pool runner caps
		// membership, so aliases cannot crowd out the exits that filled its quota.
		for _, candidate := range candidates {
			if qualifiedSet[candidate.Name] {
				qualified = append(qualified, candidate.Name)
				delete(qualifiedSet, candidate.Name)
			}
		}
	}
	for _, proxy := range proxies {
		name := strings.TrimSpace(stringValue(proxy["name"]))
		if qualifiedSet[name] {
			qualified = append(qualified, name)
		}
	}
	snapshot.Qualified = append([]string{}, qualified...)
	if err := writeSnapshot(opts.SnapshotPath, snapshot); err != nil {
		return Result{}, err
	}

	return Result{
		Profile:                ProfileID,
		SnapshotPath:           opts.SnapshotPath,
		Candidates:             len(proxies),
		Probed:                 len(observations),
		ReusedProbeCount:       reused,
		GeoIPOrder:             geoOrder,
		UnprobedCount:          len(candidates) - len(observations),
		DeduplicatedCount:      len(proxies) - len(candidates),
		Qualified:              qualified,
		StatsigCountries:       statsigCountries,
		QualifiedCount:         len(qualified),
		ObservedQualifiedCount: len(observedQualifiedSet),
		RetainedCount:          len(retainedSet),
		UnavailableCount:       len(proxies) - len(qualified) - unprobedNames,
		DurationMS:             time.Since(started).Milliseconds(),
		ChatGPTStreaming:       streaming,
	}, nil
}

func RebuildSelected(ctx context.Context, proxies []map[string]any, eligible []string, prober Prober, opts Options) (Result, error) {
	started := time.Now()
	selected, err := selectEligibleProxies(proxies, eligible)
	if err != nil {
		return Result{}, err
	}
	if len(selected) == 0 {
		if strings.TrimSpace(opts.SnapshotPath) == "" {
			return Result{}, errors.New("ChatGPT capability snapshot path is required")
		}
		if opts.Now == nil {
			opts.Now = time.Now
		}
		snapshot := Snapshot{
			Version: SnapshotVersion, Profile: ProfileID,
			UpdatedAt: opts.Now().UTC().Format(time.RFC3339Nano),
			Qualified: []string{}, Nodes: map[string]NodeState{},
		}
		if err := writeSnapshot(opts.SnapshotPath, snapshot); err != nil {
			return Result{}, err
		}
		return Result{
			Profile: ProfileID, SnapshotPath: opts.SnapshotPath,
			Qualified: []string{}, DurationMS: time.Since(started).Milliseconds(),
			ChatGPTStreaming: newStreamingSummary(opts.VerifyStreaming),
		}, nil
	}
	return Rebuild(ctx, selected, prober, opts)
}

func selectEligibleProxies(proxies []map[string]any, eligible []string) ([]map[string]any, error) {
	wanted := make(map[string]bool, len(eligible))
	for index, name := range eligible {
		name = strings.TrimSpace(name)
		if name == "" {
			return nil, fmt.Errorf("ChatGPT capability eligible candidate %d has no name", index)
		}
		if wanted[name] {
			return nil, fmt.Errorf("ChatGPT capability contains duplicate eligible candidate %q", name)
		}
		wanted[name] = true
	}
	selected := make([]map[string]any, 0, len(wanted))
	for _, proxy := range proxies {
		name := strings.TrimSpace(stringValue(proxy["name"]))
		if wanted[name] {
			selected = append(selected, proxy)
			delete(wanted, name)
		}
	}
	if len(wanted) > 0 {
		missing := make([]string, 0, len(wanted))
		for name := range wanted {
			missing = append(missing, name)
		}
		sort.Strings(missing)
		return nil, fmt.Errorf("ChatGPT capability eligible candidates are missing from subscription: %s", strings.Join(missing, ", "))
	}
	return selected, nil
}

func buildCandidates(proxies []map[string]any) ([]Candidate, map[string][]string, error) {
	byFingerprint := map[string][]string{}
	representatives := map[string]Candidate{}
	order := make([]string, 0, len(proxies))
	for i, proxy := range proxies {
		name := strings.TrimSpace(stringValue(proxy["name"]))
		if name == "" {
			return nil, nil, fmt.Errorf("ChatGPT capability candidate %d has no name", i)
		}
		fingerprint, err := proxyprobe.Fingerprint(proxy)
		if err != nil {
			return nil, nil, fmt.Errorf("fingerprint ChatGPT capability candidate %q: %w", name, err)
		}
		byFingerprint[fingerprint] = append(byFingerprint[fingerprint], name)
		if candidate, exists := representatives[fingerprint]; exists {
			candidate.Definitions = append(candidate.Definitions, cloneMap(proxy))
			representatives[fingerprint] = candidate
			continue
		}
		definition := cloneMap(proxy)
		representatives[fingerprint] = Candidate{
			Name:        name,
			Fingerprint: fingerprint,
			Proxy:       definition,
			Definitions: []map[string]any{definition},
		}
		order = append(order, fingerprint)
	}
	candidates := make([]Candidate, 0, len(order))
	for _, fingerprint := range order {
		candidates = append(candidates, representatives[fingerprint])
	}
	return candidates, byFingerprint, nil
}

func readSnapshot(path string) (Snapshot, bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Snapshot{}, false, nil
		}
		return Snapshot{}, false, fmt.Errorf("read ChatGPT capability snapshot: %w", err)
	}
	var snapshot Snapshot
	if err := json.Unmarshal(data, &snapshot); err != nil {
		return Snapshot{}, false, fmt.Errorf("decode ChatGPT capability snapshot: %w", err)
	}
	if snapshot.Version > 0 && snapshot.Version < SnapshotVersion {
		return Snapshot{}, false, nil
	}
	if snapshot.Version != SnapshotVersion {
		return Snapshot{}, false, fmt.Errorf("ChatGPT capability snapshot version must be %d, got %d", SnapshotVersion, snapshot.Version)
	}
	if snapshot.Profile != ProfileID {
		return Snapshot{}, false, fmt.Errorf("ChatGPT capability snapshot profile must be %q, got %q", ProfileID, snapshot.Profile)
	}
	if snapshot.Nodes == nil {
		return Snapshot{}, false, errors.New("ChatGPT capability snapshot nodes are required")
	}
	if snapshot.Qualified == nil {
		return Snapshot{}, false, errors.New("ChatGPT capability snapshot qualified nodes are required")
	}
	seenQualified := map[string]bool{}
	for _, name := range snapshot.Qualified {
		name = strings.TrimSpace(name)
		if name == "" {
			return Snapshot{}, false, errors.New("ChatGPT capability snapshot contains an empty qualified node")
		}
		if seenQualified[name] {
			return Snapshot{}, false, fmt.Errorf("ChatGPT capability snapshot contains duplicate qualified node %q", name)
		}
		seenQualified[name] = true
	}
	return snapshot, true, nil
}

func LoadQualified(path string) ([]string, error) {
	snapshot, exists, err := readSnapshot(path)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, fmt.Errorf("ChatGPT capability snapshot %q is unavailable; run subscription refresh", path)
	}
	return append([]string{}, snapshot.Qualified...), nil
}

func writeSnapshot(path string, snapshot Snapshot) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create ChatGPT capability snapshot directory: %w", err)
	}
	data, err := json.MarshalIndent(snapshot, "", "  ")
	if err != nil {
		return fmt.Errorf("encode ChatGPT capability snapshot: %w", err)
	}
	data = append(data, '\n')
	tmp, err := os.CreateTemp(filepath.Dir(path), ".chatgpt-capability-*.tmp")
	if err != nil {
		return fmt.Errorf("create ChatGPT capability snapshot temp file: %w", err)
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("secure ChatGPT capability snapshot temp file: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write ChatGPT capability snapshot: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close ChatGPT capability snapshot: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("publish ChatGPT capability snapshot: %w", err)
	}
	return nil
}

func cloneMap(input map[string]any) map[string]any {
	output := make(map[string]any, len(input))
	for key, value := range input {
		output[key] = value
	}
	return output
}

func stringValue(value any) string {
	if text, ok := value.(string); ok {
		return text
	}
	return ""
}

func QualifiedByProfile(result Result) map[string][]string {
	return capability.QualifiedByProfile(result)
}

func Profiles(configured []string) []string {
	return capability.Profiles(configured)
}
