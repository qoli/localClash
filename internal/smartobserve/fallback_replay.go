package smartobserve

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"localclash/internal/logarchive"
)

const fallbackPrefix = "[SmartFallback] "
const legacyFallbackPrefix = "[Smart] Fallback: "

// Keep stage diagnostics in the short archive without admitting them as
// delivery, training or reward evidence in the observation database.
func KeepInArchive(message string) bool {
	return IsObservation(message) || isFallbackRecord(message)
}

func isFallbackRecord(message string) bool {
	return strings.HasPrefix(message, fallbackPrefix) || strings.HasPrefix(message, legacyFallbackPrefix)
}

type FallbackStage struct {
	SchemaVersion   int    `json:"schema_version"`
	RequestID       string `json:"request_id"`
	Handoff         uint64 `json:"handoff"`
	Group           string `json:"group"`
	Backup          string `json:"backup"`
	Network         string `json:"network"`
	Trigger         string `json:"trigger"`
	Phase           string `json:"phase"`
	Outcome         string `json:"outcome"`
	Selection       string `json:"selection"`
	Members         int    `json:"members"`
	Candidates      int    `json:"candidates"`
	Rounds          int    `json:"rounds"`
	Launches        int    `json:"launches"`
	Distinct        int    `json:"distinct"`
	Shared          int    `json:"shared"`
	ElapsedMS       int64  `json:"elapsed_ms"`
	BudgetMS        int64  `json:"budget_ms"`
	DialID          uint64 `json:"dial_id,omitempty"`
	RelativeRequest uint64 `json:"relative_request,omitempty"`
	FlowID          string `json:"flow_id,omitempty"`
	CacheRef        string `json:"cache_ref,omitempty"`
}

type FallbackAttempt struct {
	At               time.Time      `json:"received_at"`
	Primary          *FallbackStage `json:"primary,omitempty"`
	Backup           *FallbackStage `json:"backup,omitempty"`
	ResponseObserved bool           `json:"response_observed"`
	backupAt         time.Time
}

// Retries with the same request ID do not count as repeat requests. A new
// win by the same exit starts a new publication, even within the same group.
type CachedDeadlines struct {
	Publications int `json:"publications"`
	RequestPairs int `json:"request_publication_pairs"`
	Repeated     int `json:"publications_across_requests"`
	PeakRequests int `json:"max_requests_per_publication"`
}

type FallbackReplay struct {
	SchemaVersion      int                        `json:"schema_version"`
	Since              time.Time                  `json:"since"`
	Until              time.Time                  `json:"until"`
	ArchiveRecords     int                        `json:"archive_records"`
	ArchiveGaps        int                        `json:"archive_gap_records"`
	Handoffs           int                        `json:"handoffs"`
	LegacyHandoffs     int                        `json:"legacy_handoffs"`
	LegacySingle       int                        `json:"legacy_single_distinct"`
	IdentifiedRequests int                        `json:"identified_requests"`
	MissingBackup      int                        `json:"missing_backup"`
	MissingPrimary     int                        `json:"missing_primary"`
	Duplicates         int                        `json:"duplicate_stage_records"`
	Networks           map[string]int             `json:"networks"`
	Triggers           map[string]int             `json:"triggers"`
	PrimaryOutcomes    map[string]int             `json:"primary_outcomes"`
	SingleSelections   map[string]int             `json:"single_distinct_selections"`
	SingleLaunches     map[int]int                `json:"single_distinct_launch_counts"`
	CacheDeadlines     map[string]CachedDeadlines `json:"single_cached_deadlines"`
	BackupOutcomes     map[string]int             `json:"paired_backup_outcomes"`
	Responses          map[string]int             `json:"paired_responses_observed"`
	JoinedFailures     map[string]int             `json:"independent_joined_failure_warnings"`
	BothTimeouts       map[string]int             `json:"joined_warnings_both_timeouts"`
	Events             []FallbackAttempt          `json:"events,omitempty"`
	Limitations        []string                   `json:"limitations"`
}

var legacyFallback = regexp.MustCompile(`^\[Smart\] Fallback: group=\[.*?\] backup=\[.*?\] event=(dial-failed|no-eligible-candidate) attempted=([0-9]+)$`)
var tcpResponse = regexp.MustCompile(`^\[SmartTiming\] phase=\[first-read\] trace=\[([a-f0-9]+-[a-f0-9]+)\] .* error=\[none\]$`)

func decodeFallback(raw string) (FallbackStage, error) {
	// In particular, missing launches is not evidence of a follower.
	v := FallbackStage{Members: -1, Candidates: -1, Rounds: -1, Launches: -1, Distinct: -1, Shared: -1, ElapsedMS: -1, BudgetMS: -1}
	if json.Unmarshal([]byte(raw), &v) != nil ||
		v.SchemaVersion != 1 || v.RequestID == "" || v.Handoff == 0 || v.Group == "" || v.Backup == "" || v.Group == v.Backup ||
		(v.Network != "tcp" && v.Network != "udp") || (v.Trigger != "dial-failed" && v.Trigger != "no-eligible-candidate") ||
		(v.Phase != "primary" && v.Phase != "backup") || v.Outcome == "" || v.Selection == "" ||
		min(v.Members, v.Candidates, v.Rounds, v.Launches, v.Distinct, v.Shared) < 0 || v.ElapsedMS < 0 || v.BudgetMS < 0 ||
		v.Candidates > v.Members || v.Shared > v.Distinct || v.Distinct-v.Shared > v.Launches ||
		(v.CacheRef != "" && v.Selection != "cached" && v.Selection != "stale" && v.Selection != "follower") ||
		(v.Phase == "primary" && v.Outcome == "connected") || (v.FlowID != "" && v.Outcome != "connected") {
		return v, errors.New("invalid Smart fallback stage")
	}
	return v, nil
}

type fallbackKey struct {
	request string
	ordinal uint64
}
type responseKey struct{ network, flow string }
type publicationKey struct{ network, group, ref string }

func (r *FallbackReplay) countDeadline(s *FallbackStage, cache map[publicationKey]map[string]bool) {
	if s.CacheRef == "" || s.Launches == 0 || s.Trigger != "dial-failed" ||
		(s.Outcome != "request-deadline" && s.Outcome != "attempt-deadline") {
		return
	}
	id := publicationKey{s.Network, s.Group, s.CacheRef}
	if cache[id] == nil {
		cache[id] = map[string]bool{}
	}
	if cache[id][s.RequestID] {
		return
	}
	cache[id][s.RequestID] = true
	stats := r.CacheDeadlines[s.Network]
	stats.RequestPairs++
	n := len(cache[id])
	switch n {
	case 1:
		stats.Publications++
	case 2:
		stats.Repeated++
	}
	stats.PeakRequests = max(stats.PeakRequests, n)
	r.CacheDeadlines[s.Network] = stats
}

func (r *FallbackAttempt) add(s FallbackStage, at time.Time) (bool, error) {
	dest := &r.Primary
	other := r.Backup
	if s.Phase == "backup" {
		dest, other = &r.Backup, r.Primary
	}
	if *dest != nil {
		if **dest != s {
			return false, errors.New("conflicting duplicate fallback stage")
		}
		// Prefer the first observed receipt even when files are read out of order.
		if s.Phase == "primary" && at.Before(r.At) {
			r.At = at
		}
		if s.Phase == "backup" && at.Before(r.backupAt) {
			r.backupAt = at
			if r.Primary == nil {
				r.At = at
			}
		}
		return true, nil
	}
	if other != nil && (other.Network != s.Network || other.Trigger != s.Trigger || other.Group != s.Group || other.Backup != s.Backup) {
		return false, errors.New("inconsistent fallback stages")
	}
	*dest = &s
	if s.Phase == "backup" {
		r.backupAt = at
	}
	if s.Phase == "primary" || r.At.IsZero() {
		r.At = at
	}
	return false, nil
}

// Tunnel warnings contain both errors but no request identifier. Never join a
// warning to a handoff by proximity, or count it as another handoff.
func (report *FallbackReplay) warning(message string) {
	if !strings.HasPrefix(message, "[TCP] dial ") && !strings.HasPrefix(message, "[UDP] dial ") {
		return
	}
	_, body, ok := strings.Cut(message, " error: ")
	if !ok {
		return
	}
	first, second, ok := strings.Cut(body, "\nSmart fallback \"")
	if !ok {
		return
	}
	_, second, ok = strings.Cut(second, "\": ")
	if !ok {
		return
	}
	protocol := strings.ToLower(message[1:4])
	report.JoinedFailures[protocol]++
	timeout := func(s string) bool {
		return strings.Contains(s, "context deadline exceeded") || strings.Contains(s, "i/o timeout")
	}
	if timeout(first) && timeout(second) {
		report.BothTimeouts[protocol]++
	}
}

func observedResponse(message string) (responseKey, bool) {
	if strings.HasPrefix(message, "[SmartTiming] phase=[first-read] ") {
		if m := tcpResponse.FindStringSubmatch(message); m != nil {
			return responseKey{"tcp", m[1]}, true
		}
	}
	if strings.HasPrefix(message, Prefix) && strings.Contains(message, "\"first_reply\"") {
		var e struct {
			Version int    `json:"schema_version"`
			Event   string `json:"event"`
			Network string `json:"network"`
			FlowID  string `json:"flow_id"`
			Bytes   int64  `json:"downloaded_bytes"`
		}
		if json.Unmarshal([]byte(message[len(Prefix):]), &e) == nil && e.Version == 1 && e.Network == "udp" && e.Event == "first_reply" && e.FlowID != "" && e.Bytes > 0 {
			return responseKey{"udp", e.FlowID}, true
		}
	}
	return responseKey{}, false
}

// ReplayFallbacks reads copies only. Segments from the same minute have random
// suffixes, so neither stage pairing nor response matching assumes file order.
func ReplayFallbacks(dir string, since, until time.Time, includeEvents bool) (FallbackReplay, error) {
	r := FallbackReplay{
		SchemaVersion: 1, Since: since, Until: until,
		Networks: map[string]int{}, Triggers: map[string]int{}, PrimaryOutcomes: map[string]int{},
		SingleSelections: map[string]int{}, SingleLaunches: map[int]int{},
		CacheDeadlines: map[string]CachedDeadlines{},
		BackupOutcomes: map[string]int{}, Responses: map[string]int{},
		JoinedFailures: map[string]int{}, BothTimeouts: map[string]int{},
		Limitations: []string{
			"Legacy handoffs lack protocol, launch count and request identity. Joined warnings are separate evidence and may overlap.",
			"Candidates describe the last selection round. Distinct includes shared exclusions. Launches span rounds.",
			"A backup connection or UDP association does not prove a response. Missing events, raw TCP timing or window boundaries can hide responses.",
		},
	}
	if dir == "" || since.IsZero() || !until.After(since) {
		return r, errors.New("fallback replay requires an archive and increasing receipt times")
	}
	pairs := map[fallbackKey]*FallbackAttempt{}
	responses := map[responseKey]time.Time{}
	err := readReplayArchive(dir, func(rec logarchive.Record, source string) error {
		if rec.ReceivedAt.Before(since) || !rec.ReceivedAt.Before(until) {
			return nil
		}
		r.ArchiveRecords++
		if rec.Kind == "gap" {
			r.ArchiveGaps++
			return nil
		}
		if rec.Kind != "log" {
			return nil
		}
		message := rec.Message
		if isFallbackRecord(message) {
			_, raw, ok := strings.Cut(message, fallbackPrefix)
			if !ok {
				matches := legacyFallback.FindStringSubmatch(message)
				if matches == nil {
					return fmt.Errorf("%s: malformed legacy fallback", source)
				}
				count, err := strconv.Atoi(matches[2])
				if err != nil {
					return fmt.Errorf("%s: invalid attempted count", source)
				}
				r.LegacyHandoffs++
				r.Handoffs++
				r.Networks["unknown"]++
				r.Triggers[matches[1]]++
				if count == 1 {
					r.LegacySingle++
				}
				return nil
			}
			stage, err := decodeFallback(raw)
			if err != nil {
				return fmt.Errorf("%s: %w", source, err)
			}
			key := fallbackKey{stage.RequestID, stage.Handoff}
			if pairs[key] == nil {
				pairs[key] = &FallbackAttempt{}
			}
			duplicate, err := pairs[key].add(stage, rec.ReceivedAt)
			if err != nil {
				return fmt.Errorf("%s: %w", source, err)
			}
			if duplicate {
				r.Duplicates++
			}
			return nil
		}
		if key, ok := observedResponse(message); ok && rec.ReceivedAt.After(responses[key]) {
			responses[key] = rec.ReceivedAt
		}
		r.warning(message)
		return nil
	})
	if err != nil {
		return FallbackReplay{}, err
	}
	requests := map[string]bool{}
	deadlines := map[publicationKey]map[string]bool{}
	delivered := map[responseKey]bool{}
	for k, p := range pairs {
		if s := p.Primary; s != nil {
			r.Handoffs++
			requests[k.request] = true
			r.Networks[s.Network]++
			r.Triggers[s.Trigger]++
			r.PrimaryOutcomes[s.Outcome]++
			if s.Distinct == 1 {
				r.SingleSelections[s.Selection]++
				r.SingleLaunches[s.Launches]++
				r.countDeadline(s, deadlines)
			}
			if b := p.Backup; b == nil {
				r.MissingBackup++
			} else {
				r.BackupOutcomes[b.Outcome]++
				if b.Outcome == "connected" && b.FlowID != "" {
					id := responseKey{b.Network, b.FlowID}
					if delivered[id] {
						return FallbackReplay{}, errors.New("reused backup flow identifier")
					}
					delivered[id] = true
					if !responses[id].Before(p.backupAt) {
						p.ResponseObserved = true
						r.Responses[b.Network]++
					}
				}
			}
		} else {
			r.MissingPrimary++
		}
		if includeEvents {
			r.Events = append(r.Events, *p)
		}
	}
	r.IdentifiedRequests = len(requests)
	slices.SortFunc(r.Events, func(a, b FallbackAttempt) int {
		id := func(e FallbackAttempt) *FallbackStage {
			if e.Primary != nil {
				return e.Primary
			}
			return e.Backup
		}
		x, y := id(a), id(b)
		return cmp.Or(a.At.Compare(b.At), strings.Compare(x.RequestID, y.RequestID), cmp.Compare(x.Handoff, y.Handoff))
	})
	return r, nil
}
