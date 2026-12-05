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
}

func (b *BandwidthSummary) observe(e Event) {
	switch e.Event {
	case "throughput_summary":
		b.ClosedFlowSummaries++
		b.LastSummaryAt = &e.At
		if e.DownloadedBytes != nil {
			b.CompletedDownloadBytes += *e.DownloadedBytes
		}
	case "throughput_signal":
		b.SignalEvents++
		b.LastSignalAt = &e.At
	case "throughput_window":
		b.WindowEvents++
	case "throughput_legacy_low":
		b.LegacyLowEvents++
		b.LastSignalAt = &e.At
	case "throughput_legacy_evidence":
		b.LegacyEvidenceEvents++
	case "throughput_legacy_suspect":
		b.LegacySuspectEvents++
	case "throughput_legacy_confirmed":
		b.LegacyConfirmedEvents++
	}
	if e.Bandwidth.DownloadBytesPerSec != nil {
		b.LastDownloadRate = e.Bandwidth.DownloadBytesPerSec
		b.LastRateBasis = e.Bandwidth.RateBasis
	}
}
