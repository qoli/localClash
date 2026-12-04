package smartobserve

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"time"
)

var reportJSON = regexp.MustCompile("(?s)```json[^\\n]*\\n(.*?)\\n```")

// ImportReport backfills recorded evidence, without treating report generation
// time as event time or guessing the core version from the current process.
func ImportReport(dir, path string) (int, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	if m := reportJSON.FindSubmatch(data); m != nil {
		data = m[1]
	}
	var report struct {
		CollectedAt time.Time `json:"collected_at"`
		Evidence    struct {
			Log struct {
				Lines []string `json:"lines"`
			} `json:"mihomo_log"`
			UDP struct {
				Lines []string `json:"lines"`
			} `json:"udp_reply_observations"`
		} `json:"evidence"`
	}
	if err := json.Unmarshal(data, &report); err != nil {
		return 0, fmt.Errorf("decode diagnostic report: %w", err)
	}
	if report.CollectedAt.IsZero() || report.Evidence.Log.Lines == nil {
		return 0, errors.New("diagnostic report lacks collection time or Mihomo log evidence")
	}
	path, err = filepath.Abs(path)
	if err != nil {
		return 0, err
	}
	events := []Event{}
	// Structured per-event version attribution in the report is authoritative
	// for legacy lines across an update; a single current version is not.
	versions := map[string]string{}
	for _, line := range report.Evidence.UDP.Lines {
		var row struct {
			At          string `json:"at"`
			Group       string `json:"group"`
			Node        string `json:"node"`
			Destination string `json:"destination"`
			Version     string `json:"mihomo_version"`
		}
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			return 0, fmt.Errorf("decode report UDP evidence: %w", err)
		}
		versions[digest([]string{row.At, row.Group, row.Node, row.Destination})] = row.Version
	}
	var first, last time.Time
	for i, line := range report.Evidence.Log.Lines {
		if m := logTime.FindStringSubmatch(line); m != nil {
			stamp := m[1]
			if len(stamp) > 1 && stamp[0] == '"' {
				stamp = stamp[1 : len(stamp)-1]
			}
			at, err := time.Parse(time.RFC3339Nano, stamp)
			if err != nil {
				return 0, err
			}
			if first.IsZero() || at.Before(first) {
				first = at
			}
			if last.IsZero() || at.After(last) {
				last = at
			}
		}
		e, err := Parse(line, report.CollectedAt, fmt.Sprintf("%s#evidence.mihomo_log.lines[%d]", path, i), "")
		if err != nil {
			return 0, err
		}
		if e == nil {
			continue
		}
		if e.CoreVersion == "" {
			if version := versions[digest([]string{e.OriginalAt, e.Group, e.Node, e.Destination})]; version != "" {
				e.CoreVersion = version
				missing := []string{}
				for _, key := range e.Missing {
					if key != "core_version" {
						missing = append(missing, key)
					}
				}
				e.Missing = missing
			}
		}
		events = append(events, *e)
	}
	if !first.IsZero() {
		e, _ := finish(Event{SchemaVersion: SchemaVersion, Event: "coverage", At: first, RangeStart: &first, RangeEnd: &last,
			Reason: "diagnostic_log_range; sequence_coverage_unknown; legacy_attempt_and_reply_totals_unknown"}, report.CollectedAt, path)
		e.ID = digest([]string{path, digest(data), "coverage"})
		events = append(events, e)
	}
	added := 0
	err = withStore(dir, true, func(s *store) error { var err error; added, err = s.append(events, nil); return err })
	return added, err
}
