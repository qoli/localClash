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

// Definition and dialer fingerprints survive subscription renames and revisions.
// Throughput and HTTP observations remain separate: neither is fresh admission.
type bulkObservation struct {
	Checked      time.Time       `json:"checked"`
	Mbps         float64         `json:"mbps"`
	PreviousMbps float64         `json:"previous_mbps,omitempty"`
	Probe        autoObservation `json:"probe"`
}

func (o bulkObservation) tier() string {
	switch {
	case min(o.Mbps, o.PreviousMbps) >= bulk4KMbps:
		return "4K-stable"
	case min(o.Mbps, o.PreviousMbps) >= bulkHDMbps:
		return "HD-stable"
	case o.Mbps >= bulk4KMbps:
		return "4K"
	case o.Mbps >= bulkHDMbps:
		return "HD"
	default:
		return "reserve"
	}
}

type bulkHistory struct {
	Version int                        `json:"version"`
	Nodes   map[string]bulkObservation `json:"nodes"`
}

func bulkHistoryPath(runtimeDir string) string {
	return filepath.Join(runtimeDir, poolcontract.Directory, "youtube-probe-history.json")
}

// Both pools observe the same egress identity for a matching definition and
// dialer chain. Reuse only missing GEO facts, never another pool's qualification,
// TTFB, failure counters or throughput. The bulk pool keeps its own history.
func reuseBulkGeography(runtimeDir string, candidates []autoCandidate, probes map[string]autoObservation) (int, error) {
	missing := false
	for _, candidate := range candidates {
		if probes[candidate.fingerprint].EgressProbedAt.IsZero() {
			missing = true
			break
		}
	}
	if !missing {
		return 0, nil
	}
	local, err := readAutoHistory(runtimeDir)
	if err != nil {
		return 0, fmt.Errorf("read shared local egress history: %w", err)
	}
	reused := 0
	for _, candidate := range candidates {
		current, cached := probes[candidate.fingerprint], local[candidate.fingerprint]
		if !current.EgressProbedAt.IsZero() || cached.EgressProbedAt.IsZero() {
			continue
		}
		probes[candidate.fingerprint] = current.afterEgress(egressObservation{
			IP: cached.EgressIP, CheckedAt: cached.EgressProbedAt, Error: cached.EgressError,
		})
		reused++
	}
	return reused, nil
}

func readBulkHistory(runtimeDir, revision string, candidates []autoCandidate) (map[string]bulkObservation, error) {
	history := make(map[string]bulkObservation)
	if runtimeDir == "" {
		return history, nil
	}
	data, err := os.ReadFile(bulkHistoryPath(runtimeDir))
	if err == nil {
		var saved bulkHistory
		if err := json.Unmarshal(data, &saved); err != nil {
			return nil, fmt.Errorf("decode YouTube probe history: %w", err)
		}
		if saved.Version != 1 {
			return nil, fmt.Errorf("unsupported YouTube probe history version %d", saved.Version)
		}
		if saved.Nodes != nil {
			history = saved.Nodes
		}
		for fingerprint, observation := range history {
			if observation.Probe.EgressIP != "" {
				address, err := netip.ParseAddr(observation.Probe.EgressIP)
				if err != nil {
					return nil, errors.New("YouTube probe history contains an invalid egress IP")
				}
				observation.Probe.EgressIP = address.Unmap().String()
				history[fingerprint] = observation
			}
		}
		return history, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read YouTube probe history: %w", err)
	}

	// The old name-keyed file is safe to interpret only under its exact input
	// revision. Its rates are prior observations, never current qualification.
	pool, _ := poolcontract.Lookup(poolcontract.BulkCapability)
	legacy := filepath.Join(filepath.Dir(filepath.Join(runtimeDir, pool.Path(revision))), "youtube-throughput-v1.json")
	data, err = os.ReadFile(legacy)
	if errors.Is(err, os.ErrNotExist) {
		return history, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read legacy YouTube throughput history: %w", err)
	}
	var old map[string]bulkObservation
	if err := json.Unmarshal(data, &old); err != nil {
		return nil, fmt.Errorf("decode legacy YouTube throughput history: %w", err)
	}
	for _, candidate := range candidates {
		if observation, ok := old[candidate.name]; ok {
			history[candidate.fingerprint] = observation
		}
	}
	return history, nil
}

func writeBulkHistory(runtimeDir string, candidates []autoCandidate, history map[string]bulkObservation, probes map[string]autoObservation) error {
	current := make(map[string]bulkObservation)
	for _, candidate := range candidates {
		observation, exists := history[candidate.fingerprint]
		if probe, ok := probes[candidate.fingerprint]; ok {
			observation.Probe = probe
			exists = true
		}
		if exists {
			current[candidate.fingerprint] = observation
		}
	}
	data, err := json.Marshal(bulkHistory{Version: 1, Nodes: current})
	if err != nil {
		return err
	}
	path := bulkHistoryPath(runtimeDir)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	if err := poolcontract.WriteFile(path, data); err != nil {
		return fmt.Errorf("write YouTube probe history: %w", err)
	}
	return nil
}

func (o bulkObservation) afterProbe(attempt bulkMeasurement) bulkObservation {
	probe := o.Probe
	probe.LastProbedAt = attempt.finishedAt
	probe.Cloudflare, probe.YouTube = attempt.http.cloudflare, attempt.http.youtube
	if ttfb := attempt.http.worstTTFB(); ttfb > 0 {
		probe.WorstTTFBNS = int64(ttfb)
	}
	if attempt.http.egress != nil {
		probe = probe.afterEgress(*attempt.http.egress)
	}
	if attempt.mediaProbed {
		o.Checked = attempt.finishedAt
		switch attempt.mediaStage {
		case "resolve": // A missing media URL provides no new bandwidth evidence.
		case "range":
			o.Mbps, o.PreviousMbps = 0, 0
		default:
			o.PreviousMbps, o.Mbps = o.Mbps, attempt.mbps
		}
	}
	if attempt.qualified() {
		probe.ConsecutiveFailures = 0
	} else if !attempt.httpQualified() || attempt.mediaProbed {
		probe.ConsecutiveFailures++
	}
	o.Probe = probe
	return o
}
