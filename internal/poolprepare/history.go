package poolprepare

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"time"

	"localclash/internal/poolcontract"
)

const autoHistoryVersion = 4

type autoObservation struct {
	WorstDoHNS          int64                `json:"worst_doh_ns,omitempty"`
	WorstTTFBNS         int64                `json:"worst_ttfb_ns,omitempty"`
	LastProbedAt        time.Time            `json:"last_probed_at,omitempty"`
	ConsecutiveFailures int                  `json:"consecutive_failures,omitempty"`
	Cloudflare          *httpObservation     `json:"cloudflare,omitempty"`
	YouTube             *httpObservation     `json:"youtube,omitempty"`
	Enhanced            *enhancedObservation `json:"enhanced,omitempty"`
	EgressIP            string               `json:"egress_ip,omitempty"`
	EgressProbedAt      time.Time            `json:"egress_probed_at,omitempty"`
	EgressError         string               `json:"egress_error,omitempty"`
}

type httpObservation struct {
	Node       string    `json:"node"`
	CheckedAt  time.Time `json:"checked_at"`
	DurationMS int64     `json:"duration_ms"`
	TTFBNS     int64     `json:"ttfb_ns,omitempty"`
	HTTPStatus int       `json:"http_status,omitempty"`
	Error      string    `json:"error,omitempty"`
}

type autoHistory struct {
	Version int                        `json:"version"`
	Nodes   map[string]autoObservation `json:"nodes"`
}

func readAutoHistory(runtimeDir string) (map[string]autoObservation, error) {
	observations := make(map[string]autoObservation)
	if runtimeDir == "" {
		return observations, nil
	}
	path := autoHistoryPath(runtimeDir)
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return observations, nil
	}
	if err != nil {
		return observations, fmt.Errorf("read automatic probe history: %w", err)
	}
	var saved autoHistory
	if err := json.Unmarshal(data, &saved); err != nil {
		return observations, fmt.Errorf("decode automatic probe history: %w", err)
	}
	if saved.Version != 1 && saved.Version != 2 && saved.Version != 3 && saved.Version != autoHistoryVersion {
		return observations, fmt.Errorf("unsupported automatic probe history version %d", saved.Version)
	}
	for fingerprint, observation := range saved.Nodes {
		// Pre-split history could push a fast exit to the back of every queue
		// solely because SMTP failed. Reconsider it using its measured DoH time.
		// History orders probes only. Admission still requires a fresh success.
		if saved.Version == 1 && observation.ConsecutiveFailures > 0 && observation.Enhanced.failedOnlySMTP() {
			observation.ConsecutiveFailures = 0
		}
		if observation.LastProbedAt.IsZero() {
			if observation.Cloudflare != nil {
				observation.LastProbedAt = observation.Cloudflare.CheckedAt
			}
			if observation.YouTube != nil && observation.YouTube.CheckedAt.After(observation.LastProbedAt) {
				observation.LastProbedAt = observation.YouTube.CheckedAt
			}
			if observation.Enhanced != nil && observation.Enhanced.CheckedAt.After(observation.LastProbedAt) {
				observation.LastProbedAt = observation.Enhanced.CheckedAt
			}
		}
		if observation.EgressIP != "" {
			address, err := netip.ParseAddr(observation.EgressIP)
			if err != nil {
				return nil, errors.New("automatic probe history contains an invalid egress IP")
			}
			observation.EgressIP = address.Unmap().String()
		}
		if observation.WorstDoHNS >= 0 && observation.WorstTTFBNS >= 0 && observation.ConsecutiveFailures >= 0 &&
			(observation.WorstDoHNS > 0 || observation.WorstTTFBNS > 0 || observation.ConsecutiveFailures > 0 || !observation.EgressProbedAt.IsZero()) {
			observations[fingerprint] = observation
		}
	}
	return observations, nil
}

func (o *enhancedObservation) failedOnlySMTP() bool {
	if o == nil {
		return false
	}
	smtpFailed := false
	for _, check := range o.Checks {
		if !check.Passed {
			if check.Probe != "smtp_starttls" {
				return false
			}
			smtpFailed = true
		}
	}
	return smtpFailed
}

func writeAutoHistory(runtimeDir string, candidates []autoCandidate, observations map[string]autoObservation) error {
	current := make(map[string]autoObservation)
	for _, candidate := range candidates {
		if observation, ok := observations[candidate.fingerprint]; ok {
			current[candidate.fingerprint] = observation
		}
	}
	data, err := json.Marshal(autoHistory{Version: autoHistoryVersion, Nodes: current})
	if err != nil {
		return err
	}
	if err := poolcontract.WriteFile(autoHistoryPath(runtimeDir), data); err != nil {
		return fmt.Errorf("write automatic probe history: %w", err)
	}
	return nil
}

func autoHistoryPath(runtimeDir string) string {
	return filepath.Join(runtimeDir, poolcontract.Directory, "auto-probe-history.json")
}

func (observation autoObservation) afterProbe(result measurement, checkedAt time.Time) autoObservation {
	observation.LastProbedAt = checkedAt
	if result.cloudflare != nil {
		observation.Cloudflare = result.cloudflare
	}
	if result.youtube != nil {
		observation.YouTube = result.youtube
	}
	if result.enhanced != nil {
		observation.Enhanced = result.enhanced
	}
	if result.egress != nil {
		observation = observation.afterEgress(*result.egress)
	}
	if result.worstDoH > 0 {
		observation.WorstDoHNS = result.worstDoH.Nanoseconds()
	}
	if ttfb := result.worstTTFB(); ttfb > 0 {
		observation.WorstTTFBNS = ttfb.Nanoseconds()
	}
	if result.qualified() {
		observation.ConsecutiveFailures = 0
	} else {
		observation.ConsecutiveFailures++
	}
	return observation
}

func (observation autoObservation) afterEgress(result egressObservation) autoObservation {
	observation.EgressIP = result.IP
	observation.EgressProbedAt = result.CheckedAt
	observation.EgressError = result.Error
	return observation
}
