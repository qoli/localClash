package chatgptavailable

import "localclash/internal/capability"

// StreamingSummary aggregates fresh observations without exporting the private
// streaming implementation into the communication-test protocol.
func StreamingSummary(observations []Observation, enabled bool) *capability.EnhancedProbeSummary {
	summary := newStreamingSummary(enabled)
	for _, observation := range observations {
		if summary != nil && observation.Streaming != nil {
			observation.Streaming.record(summary)
		}
	}
	return summary
}
