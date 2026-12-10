package smartobserve

import "time"

// RetainedEvidence reads existing detail and summary storage without collecting,
// migrating, maintaining retention, or calculating live rewards. Release all
// database leases before the caller streams a potentially slow download.
func RetainedEvidence(dir string, since, until time.Time) ([]Event, []MinuteSummary, error) {
	var events []Event
	var result Result
	err := withStore(dir, false, func(s *store) error {
		if err := s.visit(since, until, func(e Event) error {
			events = append(events, e)
			return nil
		}); err != nil {
			return err
		}
		return queryMinuteSummaries(s, dir, Filter{Since: since, Until: until}, until, &result)
	})
	// A retained summary is indivisible. Omit partially overlapping minutes
	// rather than exporting evidence older than the requested lower boundary.
	summaries := result.MinuteSummaries[:0]
	for _, row := range result.MinuteSummaries {
		if !row.Minute.Before(since) && !row.Minute.Add(time.Minute).After(until) {
			summaries = append(summaries, row)
		}
	}
	return events, summaries, err
}
