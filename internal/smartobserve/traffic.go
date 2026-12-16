package smartobserve

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"time"

	"localclash/internal/smartexternal"
)

// Separate from the flow/lifecycle markers so older collectors can ignore it.
const TrafficPrefix = "[TrafficSample] "

// All cells in a batch use the same manager clock and sequence. Bytes are
// deltas for that interval, including flows that closed before the next tick.
type TrafficWindow struct {
	FirstFlow   uint64    `json:"first_download_flow,omitempty"`
	LastFlow    uint64    `json:"last_download_flow,omitempty"`
	Sequence    uint64    `json:"sequence"`
	Start       time.Time `json:"start"`
	At          time.Time `json:"at"`
	Duration    string    `json:"duration"`
	Upload      int64     `json:"upload"`
	Download    int64     `json:"download"`
	Connections uint64    `json:"connections"`
}

type TrafficSample struct {
	EndpointID      string          `json:"endpoint_id,omitempty"`
	RuntimeID       string          `json:"runtime_id"`
	ConfigurationID string          `json:"configuration_id,omitempty"`
	BatchSequence   uint64          `json:"batch_sequence"`
	PartIndex       uint64          `json:"part_index"`
	PartCount       uint64          `json:"part_count"`
	Chains          []string        `json:"chains,omitempty"`
	Windows         []TrafficWindow `json:"windows"`
}

func parseTraffic(data string, received time.Time, source string) (*Event, error) {
	var e Event
	if err := json.Unmarshal([]byte(data), &e); err != nil {
		return nil, fmt.Errorf("decode traffic sample: %w", err)
	}
	t := e.Traffic
	if e.Event != "traffic_sample" || e.CoreVersion == "" || t == nil || t.RuntimeID == "" || t.BatchSequence == 0 || t.PartCount == 0 || t.PartIndex >= t.PartCount || t.Windows == nil {
		return nil, errors.New("traffic sample lacks version, runtime, batch or parts")
	}
	if t.EndpointID != "" && !smartexternal.ValidEndpointID(t.EndpointID) {
		return nil, errors.New("traffic sample has invalid endpoint ID")
	}
	if e.SourceIP != "" {
		ip, err := netip.ParseAddr(e.SourceIP)
		if err != nil {
			return nil, errors.New("traffic sample has invalid source IP")
		}
		e.SourceIP = ip.Unmap().String()
	}
	if len(t.Windows) > 0 && e.Network != "tcp" && e.Network != "udp" {
		return nil, errors.New("traffic sample requires TCP or UDP network")
	}
	var last uint64
	for _, w := range t.Windows {
		d, err := time.ParseDuration(w.Duration)
		if err != nil || d <= 0 || w.Sequence <= last || w.Start.IsZero() || w.At.IsZero() || w.Upload < 0 || w.Download < 0 || w.Connections == 0 {
			return nil, errors.New("invalid traffic sample window")
		}
		last = w.Sequence
	}
	var original struct {
		At string `json:"at"`
	}
	_ = json.Unmarshal([]byte(data), &original)
	e.OriginalAt = original.At
	if e.SourceIP == "" && len(t.Windows) > 0 {
		e.Missing = append(e.Missing, "source_ip")
	}
	e, err := finish(e, received, source)
	if err != nil {
		return nil, err
	}
	e.ID = digest([]any{e.CoreVersion, t.RuntimeID, t.BatchSequence, t.PartIndex})
	return &e, nil
}
