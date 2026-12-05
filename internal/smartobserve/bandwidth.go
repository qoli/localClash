package smartobserve

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"time"
)

// Rates measure payload received by this flow, not available link capacity or
// the application's requested bitrate. Quiet time remains in lifetime means.
type Bandwidth struct {
	RateBasis            string     `json:"rate_basis"`
	WindowStart          *time.Time `json:"window_start,omitempty"`
	DownloadBytesPerSec  *float64   `json:"download_bytes_per_second,omitempty"`
	ReferenceBytesPerSec *float64   `json:"reference_bytes_per_second,omitempty"`
	PeakBytesPerSec      *int64     `json:"peak_download_bytes_per_second,omitempty"`
	PeakRateBasis        string     `json:"peak_rate_basis,omitempty"`
	SampledDuration      string     `json:"sampled_duration,omitempty"`
	ReceivingDuration    string     `json:"receiving_duration,omitempty"`
	QuietDuration        string     `json:"no_download_duration,omitempty"`
	State                string     `json:"state,omitempty"`
}

func validateBandwidth(e Event) error {
	if e.Network != "tcp" && e.Network != "udp" {
		return errors.New("throughput observation requires TCP or UDP network")
	}
	b := e.Bandwidth
	if b == nil || e.UploadedBytes == nil || e.DownloadedBytes == nil || *e.UploadedBytes < 0 || *e.DownloadedBytes < 0 {
		return errors.New("throughput observation requires nonnegative byte measurements")
	}
	d, err := time.ParseDuration(e.Duration)
	if err != nil || d <= 0 {
		return errors.New("throughput observation requires positive measured duration")
	}
	if b.DownloadBytesPerSec == nil || math.IsNaN(*b.DownloadBytesPerSec) || math.IsInf(*b.DownloadBytesPerSec, 0) || *b.DownloadBytesPerSec < 0 {
		return errors.New("throughput observation requires measured download rate")
	}
	if b.ReferenceBytesPerSec != nil && (math.IsNaN(*b.ReferenceBytesPerSec) || math.IsInf(*b.ReferenceBytesPerSec, 0) || *b.ReferenceBytesPerSec <= 0) {
		return errors.New("throughput reference rate must be positive when available")
	}
	if b.PeakBytesPerSec != nil && *b.PeakBytesPerSec < 0 {
		return errors.New("throughput peak must be nonnegative")
	}
	// Duration is measured by the producer's monotonic clock. A router clock
	// correction can make wall timestamps differ; keep that evidence intact.
	if b.WindowStart == nil || b.WindowStart.IsZero() {
		return errors.New("throughput observation requires window start")
	}
	wantBasis := "window_average"
	if e.Event == "throughput_summary" {
		wantBasis = "connection_lifetime"
	}
	if b.RateBasis != wantBasis {
		return fmt.Errorf("throughput %s requires rate basis %s", e.Event, wantBasis)
	}
	for _, duration := range []string{b.SampledDuration, b.ReceivingDuration, b.QuietDuration} {
		if duration != "" {
			v, err := time.ParseDuration(duration)
			if err != nil || v < 0 {
				return errors.New("invalid throughput sample duration")
			}
		}
	}
	return nil
}

var legacyThroughput = regexp.MustCompile(`\[SmartMonitor\] (Observed low throughput|Throughput evidence|Suspect active connection|Confirmed active degradation): group=\[(.*?)\] node=\[(.*?)\] wildcard=\[(.*?)\](.*)$`)
var legacyThroughputField = regexp.MustCompile(`(?:^| )([a-z-]+)=\[([^\]]*)\]`)

func parseLegacyThroughput(message string, at time.Time, originalAt, basis string, received time.Time, source, version string) (*Event, error) {
	m := legacyThroughput.FindStringSubmatch(message)
	if m == nil {
		return nil, nil
	}
	kinds := map[string]string{"Observed low throughput": "throughput_legacy_low", "Throughput evidence": "throughput_legacy_evidence", "Suspect active connection": "throughput_legacy_suspect", "Confirmed active degradation": "throughput_legacy_confirmed"}
	e := Event{SchemaVersion: SchemaVersion, Event: kinds[m[1]], At: at, OriginalAt: originalAt, TimeBasis: basis,
		CoreVersion: version, Group: m[2], Node: m[3], Destination: m[4],
		Bandwidth: &Bandwidth{RateBasis: "legacy_rounded"},
		Missing:   []string{"flow_id", "source_ip", "address_family", "target", "application_demand", "peak_download_rate"}}
	fields := map[string]string{}
	for _, field := range legacyThroughputField.FindAllStringSubmatch(m[5], -1) {
		fields[field[1]] = field[2]
	}
	e.Reason, e.Duration, e.Network = fields["reason"], fields["duration"], fields["network"]
	if raw, ok := fields["observation"]; ok {
		v, err := strconv.ParseUint(raw, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("invalid legacy throughput observation %q", raw)
		}
		e.Observation = &v
	}
	if e.Network == "" {
		e.Missing = append(e.Missing, "network")
	}
	for key, target := range map[string]**int64{"upload": &e.UploadedBytes, "download": &e.DownloadedBytes} {
		if raw, ok := fields[key]; ok {
			v, err := strconv.ParseInt(raw, 10, 64)
			if err != nil || v < 0 {
				return nil, fmt.Errorf("invalid legacy throughput %s: %q", key, raw)
			}
			*target = &v
		}
	}
	for key, target := range map[string]**float64{"reference-bytes-per-second": &e.Bandwidth.ReferenceBytesPerSec, "observed-bytes-per-second": &e.Bandwidth.DownloadBytesPerSec} {
		if raw, ok := fields[key]; ok {
			v, err := strconv.ParseFloat(raw, 64)
			if err != nil || math.IsInf(v, 0) || math.IsNaN(v) || v < 0 {
				return nil, fmt.Errorf("invalid legacy throughput rate %s: %q", key, raw)
			}
			// The old producer prints zero for an unavailable reference/rate.
			if v > 0 {
				*target = &v
			}
		}
	}
	if e.Duration != "" {
		d, err := time.ParseDuration(e.Duration)
		if err != nil || d <= 0 {
			return nil, fmt.Errorf("invalid legacy throughput duration %q", e.Duration)
		}
		if e.DownloadedBytes != nil {
			rate := float64(*e.DownloadedBytes) / d.Seconds()
			e.Bandwidth.DownloadBytesPerSec, e.Bandwidth.RateBasis = &rate, "window_average"
		}
	}
	if e.Bandwidth.DownloadBytesPerSec == nil {
		e.Missing = append(e.Missing, "download_rate")
	}
	e, err := finish(e, received, source)
	return &e, err
}
