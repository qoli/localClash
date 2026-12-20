package smartobserve

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"time"

	"localclash/internal/smartexternal"
)

// ResponseEvidence is an optional local evidence side table, not a Mihomo log
// extension. Encrypted traffic counters cannot supply these application facts.
// References name independently checkable evidence, never credentials.
type ResponseEvidence struct {
	SchemaVersion int                `json:"schema_version"`
	Reporter      string             `json:"reporter"`
	RequestID     string             `json:"request_id"`
	Scope         DeliveryScope      `json:"scope"`
	Host          string             `json:"host"`
	RequestClass  string             `json:"request_class"`
	PayloadBytes  int64              `json:"payload_bytes"`
	SentAt        time.Time          `json:"sent_at"`
	Deadline      time.Time          `json:"deadline"`
	ReplyAt       *time.Time         `json:"reply_at,omitempty"`
	ObservedAt    time.Time          `json:"observed_at"`
	ReceivedAt    time.Time          `json:"received_at"`
	ExpectedBasis DemandBasis        `json:"expected_basis"`
	PairBasis     DemandBasis        `json:"pair_basis"`
	PathBasis     DemandBasis        `json:"path_basis"`
	TimingBasis   DemandBasis        `json:"timing_basis"`
	FailureScope  string             `json:"failure_scope"` // unknown, host_on_path, exit_confirmed
	FailureBasis  DemandBasis        `json:"failure_basis"`
	FaultID       string             `json:"fault_id,omitempty"`
	Reference     *ResponseReference `json:"healthy_reference,omitempty"`
}

type ResponseReference struct {
	Host         string      `json:"host"`
	Network      string      `json:"network"`
	RequestClass string      `json:"request_class"`
	PayloadBytes int64       `json:"payload_bytes"`
	Latency      string      `json:"latency"`
	At           time.Time   `json:"at"`
	Basis        DemandBasis `json:"basis"`
}

func (r ResponseEvidence) key() string {
	return digest([]string{r.Reporter, r.Scope.SourceIP, r.RequestID})
}

func responseBasis(b DemandBasis) bool {
	return hasDemandBasis(b, "application", "endpoint", "verified_protocol")
}

func networkTimingBasis(b DemandBasis) bool {
	return hasDemandBasis(b, "application_network", "endpoint_network", "verified_network")
}

func validateResponseEvidence(r *ResponseEvidence) error {
	if r.SchemaVersion != 1 || r.Reporter == "" || r.RequestID == "" || r.RequestClass == "" || r.PayloadBytes < 0 || r.SentAt.IsZero() ||
		!r.Deadline.After(r.SentAt) || r.ObservedAt.Before(r.SentAt) || r.ReceivedAt.Before(r.ObservedAt) || r.ReceivedAt.IsZero() {
		return errors.New("response evidence needs request identity, class and consistent send/deadline/observation/receipt clocks")
	}
	// Reuse the established evidence scope validation, without claiming a
	// content target, demand or successful task from a response record.
	d := DeliveryDemand{SchemaVersion: 1, Reporter: r.Reporter, TaskID: r.RequestID, Scope: r.Scope, Host: r.Host,
		StartedAt: r.SentAt, Deadline: r.Deadline, ObservedAt: r.ObservedAt, ReceivedAt: r.ReceivedAt,
		DemandAtDeadline: "unknown", PathAttribution: "unknown"}
	if err := validateDeliveryDemand(&d); err != nil {
		return err
	}
	r.Scope, r.Host = d.Scope, d.Host
	if r.ReplyAt != nil && (r.ReplyAt.Before(r.SentAt) || r.ReplyAt.After(r.ObservedAt)) {
		return errors.New("matched reply is outside the observed request interval")
	}
	if !slices.Contains([]string{"unknown", "host_on_path", "exit_confirmed"}, r.FailureScope) {
		return errors.New("response failure_scope requires unknown, host_on_path or exit_confirmed")
	}
	if r.Reference != nil {
		ref := r.Reference
		host, err := observationHost(ref.Host)
		if err != nil {
			return err
		}
		ref.Host = host
		latency, err := time.ParseDuration(ref.Latency)
		if err != nil || latency <= 0 || ref.At.IsZero() || ref.At.After(r.ObservedAt) || ref.PayloadBytes < 0 ||
			(ref.Network != "tcp" && ref.Network != "udp") || ref.RequestClass == "" {
			return errors.New("healthy response reference needs a valid latency, clock and request class")
		}
	}
	return nil
}

func loadResponseEvidence(dir string) ([]ResponseEvidence, string, error) {
	raw, err := os.ReadFile(filepath.Join(dir, "response-evidence.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	var file struct {
		SchemaVersion int                `json:"schema_version"`
		Records       []ResponseEvidence `json:"records"`
	}
	if err := decodeShadowInput(raw, &file); err != nil {
		return nil, "", fmt.Errorf("response evidence: %w", err)
	}
	if file.SchemaVersion != 1 || file.Records == nil {
		return nil, "", errors.New("response evidence requires schema_version 1 and records")
	}
	for i := range file.Records {
		if err := validateResponseEvidence(&file.Records[i]); err != nil {
			return nil, "", fmt.Errorf("response evidence %d: %w", i, err)
		}
	}
	return file.Records, digest(file), nil
}

// A request is counted once. Pending -> timeout -> matched late reply can add
// information; neither a changed path nor a rewritten deadline is a new trial.
func visibleResponses(in []ResponseEvidence, f Filter, now time.Time) ([]ResponseEvidence, error) {
	groups := map[string][]ResponseEvidence{}
	for _, r := range in {
		if r.ObservedAt.After(now) || r.ReceivedAt.After(now) || !f.Until.IsZero() && !r.ReceivedAt.Before(f.Until) || !scopeMatchesFilter(r.Scope, r.Host, f) {
			continue
		}
		groups[r.key()] = append(groups[r.key()], r)
	}
	keys := make([]string, 0, len(groups))
	for k := range groups {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := []ResponseEvidence{}
	for _, key := range keys {
		rows := groups[key]
		sort.Slice(rows, func(i, j int) bool {
			if !rows[i].ObservedAt.Equal(rows[j].ObservedAt) {
				return rows[i].ObservedAt.Before(rows[j].ObservedAt)
			}
			return rows[i].ReceivedAt.Before(rows[j].ReceivedAt)
		})
		first, last := rows[0], rows[0]
		reply := first.ReplyAt
		for _, r := range rows {
			if r.Scope.key() != first.Scope.key() || r.Host != first.Host || r.RequestClass != first.RequestClass || r.PayloadBytes != first.PayloadBytes || !r.SentAt.Equal(first.SentAt) || !r.Deadline.Equal(first.Deadline) {
				return nil, fmt.Errorf("response %s changed request identity, path or deadline", r.RequestID)
			}
			if reply != nil && (r.ReplyAt == nil || !r.ReplyAt.Equal(*reply)) {
				return nil, fmt.Errorf("response %s rewrote its established reply", r.RequestID)
			}
			// Missing fields in a later factual update cannot erase an already
			// established expectation, attribution or healthy reference.
			for _, pair := range [][2]*DemandBasis{{&last.ExpectedBasis, &r.ExpectedBasis}, {&last.PairBasis, &r.PairBasis}, {&last.PathBasis, &r.PathBasis}, {&last.TimingBasis, &r.TimingBasis}, {&last.FailureBasis, &r.FailureBasis}} {
				if pair[0].Reference != "" {
					if pair[1].Reference != "" && *pair[0] != *pair[1] {
						return nil, fmt.Errorf("response %s rewrote an established evidence basis", r.RequestID)
					}
					*pair[1] = *pair[0]
				}
			}
			if last.FailureScope != "unknown" {
				if r.FailureScope != "unknown" && r.FailureScope != last.FailureScope {
					return nil, fmt.Errorf("response %s rewrote its failure attribution", r.RequestID)
				}
				r.FailureScope, r.FaultID = last.FailureScope, last.FaultID
			}
			if last.Reference != nil {
				if r.Reference != nil && digest(last.Reference) != digest(r.Reference) {
					return nil, fmt.Errorf("response %s rewrote its healthy reference", r.RequestID)
				}
				r.Reference = last.Reference
			}
			if r.ObservedAt.Equal(last.ObservedAt) {
				a, b := r, last
				a.ReceivedAt, b.ReceivedAt = time.Time{}, time.Time{}
				if digest(a) != digest(b) {
					return nil, fmt.Errorf("conflicting response %s", r.RequestID)
				}
				continue
			}
			reply, last = r.ReplyAt, r
		}
		out = append(out, last)
	}
	return out, nil
}

func comparableResponseReference(r ResponseEvidence) (time.Duration, bool) {
	ref := r.Reference
	if ref == nil || !networkTimingBasis(r.TimingBasis) || !networkTimingBasis(ref.Basis) || ref.Host != r.Host || ref.Network != r.Scope.Network ||
		ref.RequestClass != r.RequestClass || ref.At.After(r.SentAt) || r.SentAt.Sub(ref.At) >= 5*time.Minute {
		return 0, false
	}
	if (ref.PayloadBytes == 0) != (r.PayloadBytes == 0) || ref.PayloadBytes > 0 && float64(max(ref.PayloadBytes, r.PayloadBytes))/float64(min(ref.PayloadBytes, r.PayloadBytes)) > 2 {
		return 0, false
	}
	d, err := time.ParseDuration(ref.Latency)
	return d, err == nil && d > 0
}

func scoreResponseEvidence(records []ResponseEvidence, roles HostRolePolicy, now time.Time) []CapabilityProof {
	out := []CapabilityProof{}
	positiveGroups := map[string][]CapabilityProof{}
	for _, r := range records {
		matched := responseBasis(r.ExpectedBasis) && responseBasis(r.PairBasis) && responseBasis(r.PathBasis) && r.ReplyAt != nil
		timedOut := !r.ObservedAt.Before(r.Deadline) && (r.ReplyAt == nil || r.ReplyAt.After(r.Deadline))
		failureKnown := responseBasis(r.ExpectedBasis) && responseBasis(r.PathBasis) && responseBasis(r.FailureBasis) && r.FailureScope != "unknown"
		for _, role := range roles.match(r.Host).ScoringRoles {
			if role == ScoreBandwidth {
				continue
			}
			p := CapabilityProof{ID: digest([]any{r.key(), role}), Role: role, Kind: "matched_response", Scope: r.Scope, Hosts: []string{r.Host}, Start: r.SentAt, ReceivedAt: r.ReceivedAt,
				EventIDs: []string{}, TaskIDs: []string{r.key()}, Reasons: []string{}, State: "unknown_missing_matched_expected_reply"}
			good := matched && !r.ReplyAt.After(r.Deadline)
			if good {
				p.EvidenceAt = r.SentAt
				p.Duration = r.ReplyAt.Sub(r.SentAt).String()
				p.Reasons = append(p.Reasons, "matched_expected_response_with_path_reference")
			} else if timedOut && failureKnown {
				p.EvidenceAt, p.FaultID, p.FailureScope = r.Deadline, r.FaultID, r.FailureScope
				if p.FaultID == "" {
					p.FaultID = r.key()
				}
				p.Reasons = append(p.Reasons, "expected_response_missed_evidenced_deadline", "deadline_is_request_specific_not_universal_timeout")
			} else {
				p.Reasons = append(p.Reasons, "idle_unpaired_traffic_or_unattributed_timeout_is_unknown")
			}
			key := digest([]any{role, r.Scope, r.Host, r.RequestClass})
			if role == ScoreStability {
				if good {
					p.RawPoints = 10
					p.State = "supporting_reply_requires_three_intervals"
				} else if timedOut && failureKnown {
					p.RawPoints = -10
					p.State = "qualified"
				}
			} else {
				baseline, comparable := comparableResponseReference(r)
				key = digest([]any{role, r.Scope, r.Host, r.RequestClass, r.Reference})
				if comparable && matched {
					latency := r.ReplyAt.Sub(r.SentAt)
					ratio := (baseline.Seconds() - latency.Seconds()) / baseline.Seconds()
					if good && ratio > 0 {
						p.RawPoints = 5 * min(1, ratio)
						p.State = "supporting_reply_requires_two_comparable_requests"
					} else if failureKnown && ratio < 0 {
						p.RawPoints = -5 * min(1, -ratio)
						p.State = "qualified"
						p.EvidenceAt, p.FaultID, p.FailureScope = *r.ReplyAt, r.FaultID, r.FailureScope
						if timedOut {
							p.EvidenceAt = r.Deadline
						}
						if p.FaultID == "" {
							p.FaultID = r.key()
						}
					}
				} else if comparable && timedOut && failureKnown {
					p.RawPoints = -5
					p.State = "qualified"
				}
				if !comparable {
					p.RawPoints = 0
					p.State = "unknown_comparable_network_reference"
					p.Reasons = append(p.Reasons, "missing_same_host_class_size_healthy_network_timing_reference")
				}
			}
			if p.RawPoints > 0 {
				positiveGroups[key] = append(positiveGroups[key], p)
				p.RawPoints = 0
			}
			out = append(out, p)
		}
	}
	keys := make([]string, 0, len(positiveGroups))
	for k := range positiveGroups {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, key := range keys {
		proofs := positiveGroups[key]
		sort.Slice(proofs, func(i, j int) bool {
			if !proofs[i].EvidenceAt.Equal(proofs[j].EvidenceAt) {
				return proofs[i].EvidenceAt.After(proofs[j].EvidenceAt)
			}
			return proofs[i].ID < proofs[j].ID
		})
		chosen := []CapabilityProof{}
		for _, p := range proofs {
			if now.Sub(p.EvidenceAt) >= smartexternal.Lifetime {
				continue
			}
			if p.Role == ScoreStability {
				if len(chosen) > 0 && chosen[len(chosen)-1].Start.Sub(p.Start) < 30*time.Second {
					continue
				}
			}
			chosen = append(chosen, p)
			need := 2
			if p.Role == ScoreStability {
				need = 3
			}
			if len(chosen) == need {
				break
			}
		}
		need := 2
		if proofs[0].Role == ScoreStability {
			need = 3
		}
		if len(chosen) < need {
			continue
		}
		p := chosen[0]
		p.Kind, p.State, p.Confidence = "confirmed_response_series", "qualified", 1
		p.Duration = ""
		p.EventIDs, p.TaskIDs, p.RawPoints = []string{}, []string{}, math.Inf(1)
		ids := []string{}
		for _, part := range chosen {
			p.Start, p.EvidenceAt, p.ReceivedAt = minTime(p.Start, part.Start), minTime(p.EvidenceAt, part.EvidenceAt), maxTime(p.ReceivedAt, part.ReceivedAt)
			p.TaskIDs = append(p.TaskIDs, part.TaskIDs...)
			p.RawPoints = min(p.RawPoints, part.RawPoints)
			ids = append(ids, part.ID)
		}
		p.ID = digest(ids)
		p.Reasons = append(p.Reasons, "distinct_referenced_requests_not_log_line_count", "freshness_from_oldest_request_in_series")
		out = append(out, p)
	}
	return out
}
