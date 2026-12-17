// Package smartobserve maintains evidence for future Smart policy decisions.
// It consumes logs only; it never writes routing policy or selects a proxy.
package smartobserve

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"localclash/internal/smartexternal"
)

const SchemaVersion = 1
const Prefix = "[SmartObservation] "

// A distinct marker lets older UDP-only consumers ignore bandwidth events
// rather than stop collection on an unknown structured event.
const ThroughputPrefix = "[SmartThroughput] "

// Event keeps occurrence and receipt separate. Empty identity/version and nil
// counters mean unknown, never a successful attempt or a zero measurement.
type Event struct {
	Manifest        *DecisionManifest          `json:"reward_snapshot,omitempty"`
	SchemaVersion   int                        `json:"schema_version"`
	ID              string                     `json:"id"`
	Event           string                     `json:"event"`
	At              time.Time                  `json:"at"`
	OriginalAt      string                     `json:"original_at"`
	ReceivedAt      time.Time                  `json:"received_at"`
	TimeBasis       string                     `json:"time_basis"`
	RuntimeID       string                     `json:"runtime_id,omitempty"`
	ConfigurationID string                     `json:"configuration_id,omitempty"`
	ExternalReward  *ExternalRewardObservation `json:"external_reward,omitempty"`
	Decision        *DecisionRecord            `json:"reward_decision,omitempty"`
	Revocation      *smartexternal.Revocation  `json:"revocation,omitempty"`
	CoreVersion     string                     `json:"core_version,omitempty"`
	ConfigSHA256    string                     `json:"config_sha256,omitempty"`
	FlowID          string                     `json:"flow_id,omitempty"`
	Group           string                     `json:"group,omitempty"`
	Node            string                     `json:"node,omitempty"`
	NodeFingerprint string                     `json:"node_fingerprint,omitempty"`
	Target          string                     `json:"target,omitempty"`
	Destination     string                     `json:"destination,omitempty"`
	Network         string                     `json:"network,omitempty"`
	AddressFamily   string                     `json:"address_family,omitempty"`
	SourceIP        string                     `json:"source_ip,omitempty"`
	SourcePort      uint16                     `json:"source_port,omitempty"`
	DestinationIP   string                     `json:"destination_ip,omitempty"`
	DestinationPort uint16                     `json:"destination_port,omitempty"`
	Inbound         string                     `json:"inbound,omitempty"`
	UploadedBytes   *int64                     `json:"uploaded_bytes,omitempty"`
	DownloadedBytes *int64                     `json:"downloaded_bytes,omitempty"`
	Duration        string                     `json:"duration,omitempty"`
	ReplyLatency    string                     `json:"reply_latency,omitempty"`
	Until           *time.Time                 `json:"until,omitempty"`
	RangeStart      *time.Time                 `json:"range_start,omitempty"`
	RangeEnd        *time.Time                 `json:"range_end,omitempty"`
	Reason          string                     `json:"reason,omitempty"`
	Observation     *uint64                    `json:"observation,omitempty"`
	Bandwidth       *Bandwidth                 `json:"bandwidth,omitempty"`
	Traffic         *TrafficSample             `json:"traffic,omitempty"`
	Missing         []string                   `json:"missing,omitempty"`
	Source          string                     `json:"source"`
}

func digest(v any) string {
	b, _ := json.Marshal(v)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func finish(e Event, received time.Time, source string) (Event, error) {
	if e.SchemaVersion != SchemaVersion {
		return Event{}, fmt.Errorf("unsupported Smart observation schema %d", e.SchemaVersion)
	}
	if e.Event == "" || e.At.IsZero() {
		return Event{}, errors.New("Smart observation lacks event or occurrence time")
	}
	if e.OriginalAt == "" {
		e.OriginalAt = e.At.Format("2006-01-02T15:04:05.000000000Z07:00")
	}
	if (e.Event == "throughput_signal" || e.Event == "throughput_window") && e.FlowID != "" {
		// Signals may recur during one connection; lifecycle events remain once
		// per flow so existing databases keep their original deduplication keys.
		e.ID = digest([]string{e.CoreVersion, e.Group, e.FlowID, e.Event, e.OriginalAt, e.Reason})
	} else if e.FlowID != "" {
		e.ID = digest([]string{e.CoreVersion, e.Group, e.FlowID, e.Event})
	} else if e.Bandwidth != nil {
		e.ID = digest([]any{e.Event, e.OriginalAt, e.Group, e.Node, e.Destination, e.Network, e.Duration, e.UploadedBytes, e.DownloadedBytes, e.Reason, e.Observation, e.Bandwidth})
	} else {
		e.ID = digest([]any{e.Event, e.At.Format(time.RFC3339Nano), e.Group, e.Node, e.Destination, e.Duration, e.UploadedBytes, e.Until, e.Reason})
	}
	e.ReceivedAt, e.Source = received, source
	if e.TimeBasis == "" {
		e.TimeBasis = "source"
	}
	if e.CoreVersion == "" {
		e.Missing = append(e.Missing, "core_version")
	}
	if e.Node != "" && e.NodeFingerprint == "" {
		e.Missing = append(e.Missing, "node_fingerprint")
	}
	return e, nil
}

var legacyUDP = regexp.MustCompile(`\[SmartMonitor\] Denied unanswered UDP exit: group=\[(.*?)\] node=\[(.*?)\] wildcard=\[(.*?)\] target=\[(.*?)\] duration=\[(.*?)\] upload=\[(\d+)\] until=\[(.*?)\]`)
var logTime = regexp.MustCompile(`(?:^|\s)time=("[^"]+"|[^ ]+)`)
var logMessage = regexp.MustCompile(`(?:^|\s)msg=("(?:[^"\\]|\\.)*")`)

func IsObservation(message string) bool {
	// A fallback group label can itself contain an observation marker.
	if isFallbackRecord(message) {
		return false
	}
	return strings.Contains(message, Prefix) || strings.Contains(message, ThroughputPrefix) || strings.Contains(message, TrafficPrefix) || strings.Contains(message, ExternalRewardPrefix) || strings.Contains(message, DecisionPrefix) || strings.Contains(message, DecisionManifestPrefix) || strings.Contains(message, "[SmartMonitor]")
}

// Parse accepts controller payloads and logrus text. The controller's legacy
// payload has no occurrence timestamp; receipt is explicitly labeled instead.
func Parse(message string, received time.Time, source, version string) (*Event, error) {
	if !IsObservation(message) {
		return nil, nil
	}
	return parseObservation(message, received, source, version)
}

func parseObservation(message string, received time.Time, source, version string) (*Event, error) {
	at, basis := received, "received"
	originalAt := ""
	if m := logTime.FindStringSubmatch(message); m != nil {
		stamp := strings.Trim(m[1], `"`)
		originalAt = stamp
		var err error
		at, err = time.Parse(time.RFC3339Nano, stamp)
		if err != nil {
			return nil, fmt.Errorf("parse Mihomo occurrence time: %w", err)
		}
		basis = "source"
	}
	if m := logMessage.FindStringSubmatch(message); m != nil {
		decoded, err := strconv.Unquote(m[1])
		if err != nil {
			return nil, err
		}
		message = decoded
	}
	if i := strings.Index(message, DecisionManifestPrefix); i >= 0 {
		return parseDecisionManifest(message[i+len(DecisionManifestPrefix):], received, source)
	}
	if i := strings.Index(message, DecisionPrefix); i >= 0 {
		return parseDecision(message[i+len(DecisionPrefix):], received, source)
	}
	if i := strings.Index(message, ExternalRewardPrefix); i >= 0 {
		return parseExternalReward(message[i+len(ExternalRewardPrefix):], received, source)
	}
	if i := strings.Index(message, TrafficPrefix); i >= 0 {
		return parseTraffic(message[i+len(TrafficPrefix):], received, source)
	}
	wirePrefix := Prefix
	if strings.Contains(message, ThroughputPrefix) {
		wirePrefix = ThroughputPrefix
	}
	if i := strings.Index(message, wirePrefix); i >= 0 {
		var e Event
		if err := json.Unmarshal([]byte(message[i+len(wirePrefix):]), &e); err != nil {
			return nil, fmt.Errorf("decode Smart observation: %w", err)
		}
		var original struct {
			At string `json:"at"`
		}
		_ = json.Unmarshal([]byte(message[i+len(wirePrefix):]), &original)
		e.OriginalAt = original.At
		if e.FlowID == "" || e.Group == "" || e.Node == "" || e.CoreVersion == "" {
			return nil, errors.New("structured Smart observation lacks flow, group, node or core version")
		}
		switch e.Event {
		case "association_opened", "first_write", "first_reply", "no_reply", "association_closed":
			if e.Network != "udp" {
				return nil, errors.New("UDP lifecycle observation requires UDP network")
			}
		case "throughput_signal", "throughput_window", "throughput_summary":
			if err := validateBandwidth(e); err != nil {
				return nil, err
			}
		default:
			return nil, fmt.Errorf("unknown Smart observation event %q", e.Event)
		}
		e, err := finish(e, received, source)
		return &e, err
	}
	m := legacyUDP.FindStringSubmatch(message)
	if m == nil {
		return parseLegacyThroughput(message, at, originalAt, basis, received, source, version)
	}
	upload, err := strconv.ParseInt(m[6], 10, 64)
	if err != nil {
		return nil, err
	}
	until, err := time.Parse(time.RFC3339Nano, m[7])
	if err != nil {
		return nil, err
	}
	e, err := finish(Event{SchemaVersion: SchemaVersion, Event: "cooldown", At: at, TimeBasis: basis,
		CoreVersion: version, Group: m[1], Node: m[2], Destination: m[3], Target: m[4],
		Network: "udp", Duration: m[5], UploadedBytes: &upload, Until: &until,
		Missing: []string{"flow_id", "source_ip", "address_family", "attempts", "replies"}}, received, source)
	if originalAt != "" {
		e.OriginalAt = originalAt
	}
	return &e, err
}
