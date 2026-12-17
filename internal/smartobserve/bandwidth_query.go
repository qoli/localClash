package smartobserve

import "time"

// Phase counts stay separate: old evidence/suspect/confirmed messages have no
// flow identity and cannot be added to obtain a count of slow connections.
type BandwidthSummary struct {
	SignalEvents           uint64     `json:"signal_events"`
	WindowEvents           uint64     `json:"window_events"`
	ClosedFlowSummaries    uint64     `json:"closed_flow_summaries"`
	LegacyLowEvents        uint64     `json:"legacy_low_events"`
	LegacyEvidenceEvents   uint64     `json:"legacy_evidence_events"`
	LegacySuspectEvents    uint64     `json:"legacy_suspect_events"`
	LegacyConfirmedEvents  uint64     `json:"legacy_confirmed_events"`
	LastSignalAt           *time.Time `json:"last_signal_at,omitempty"`
	LastSummaryAt          *time.Time `json:"last_summary_at,omitempty"`
	LastDownloadRate       *float64   `json:"last_download_bytes_per_second,omitempty"`
	LastRateBasis          string     `json:"last_rate_basis,omitempty"`
	CompletedDownloadBytes int64      `json:"completed_download_bytes"`
	lastRateAt             time.Time
	lastRateID             string
}

func (b *BandwidthSummary) observe(e Event) {
	// Immutable files in a minute have random suffixes. Their traversal order
	// cannot determine which measurement is latest. Match the time/ID index.
	latest := func(dst **time.Time) {
		if *dst == nil || e.At.After(**dst) {
			at := e.At
			*dst = &at
		}
	}
	switch e.Event {
	case "throughput_summary":
		b.ClosedFlowSummaries++
		latest(&b.LastSummaryAt)
		if e.DownloadedBytes != nil {
			b.CompletedDownloadBytes += *e.DownloadedBytes
		}
	case "throughput_signal":
		b.SignalEvents++
		latest(&b.LastSignalAt)
	case "throughput_window":
		b.WindowEvents++
	case "throughput_legacy_low":
		b.LegacyLowEvents++
		latest(&b.LastSignalAt)
	case "throughput_legacy_evidence":
		b.LegacyEvidenceEvents++
	case "throughput_legacy_suspect":
		b.LegacySuspectEvents++
	case "throughput_legacy_confirmed":
		b.LegacyConfirmedEvents++
	}
	if e.Bandwidth.DownloadBytesPerSec != nil && (b.LastDownloadRate == nil ||
		e.At.After(b.lastRateAt) || e.At.Equal(b.lastRateAt) && e.ID > b.lastRateID) {
		b.LastDownloadRate = e.Bandwidth.DownloadBytesPerSec
		b.LastRateBasis = e.Bandwidth.RateBasis
		b.lastRateAt, b.lastRateID = e.At, e.ID
	}
}
