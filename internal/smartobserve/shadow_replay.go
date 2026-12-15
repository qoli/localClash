package smartobserve

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"localclash/internal/logarchive"
	"localclash/internal/smartexternal"
)

type ShadowChange struct {
	ID             string   `json:"id"`
	Kind           string   `json:"kind"`
	Reasons        []string `json:"reasons"`
	Removed        bool     `json:"removed,omitempty"`
	WithdrawalIDs  []string `json:"withdrawal_evidence_ids,omitempty"`
	PreviousPoints *float64 `json:"previous_points,omitempty"`
	CurrentPoints  *float64 `json:"current_points,omitempty"`
}

type ShadowReplayOptions struct {
	Since         time.Time
	Until         time.Time
	Filter        Filter
	IncludeFrames bool
}

type ShadowReplay struct {
	SchemaVersion          int                        `json:"schema_version"`
	Mode                   string                     `json:"mode"`
	SnapshotBasis          string                     `json:"snapshot_basis"`
	Since                  time.Time                  `json:"since"`
	Until                  time.Time                  `json:"until"`
	TrafficParts           int                        `json:"unique_traffic_parts"`
	ArchiveGaps            int                        `json:"archive_gap_records"`
	SnapshotCount          int                        `json:"shadow_snapshot_count"`
	Last                   ShadowQuality              `json:"last"`
	Frames                 []ShadowQuality            `json:"frames,omitempty"`
	RecordedReference      ReplayResult               `json:"recorded_relative_reference"`
	ScoreComparison        CapabilityReplayComparison `json:"capability_score_comparison"`
	BandwidthComparison    BandwidthReplayComparison  `json:"bandwidth_score_comparison"`
	CandidateWinnerChanges *int                       `json:"candidate_winner_changes"`
	Limitations            []string                   `json:"limitations"`
}

// ReplayQuality evaluates new observations on an explicit receipt clock. It
// never bootstraps a workspace, opens the live database or calls a controller.
func ReplayQuality(archive, inputsDir string, options ShadowReplayOptions) (ShadowReplay, error) {
	out := ShadowReplay{SchemaVersion: 1, Mode: "offline_shadow_replay", SnapshotBasis: "hypothetical_30s_receipt_clock_not_smart_publications",
		Since: options.Since, Until: options.Until, Limitations: []string{
			"input archive, host roles, service mapping and demand evidence are read-only evaluation inputs",
			"new physical rates and signed task deficits are not on the same scale as existing relative Smart points",
			"recorded relative reference describes observed decisions; new winner changes and application benefits remain unknown",
			"source, service and network filters apply to shadow output; the recorded relative reference covers the full time interval",
			"a complete received batch does not prove gap-free archive coverage or endpoint byte correctness",
		}}
	if options.Since.IsZero() || !options.Until.After(options.Since) {
		return out, errors.New("quality replay requires --since and a later --until")
	}
	in, err := loadShadowInputs(inputsDir)
	if err != nil {
		return out, err
	}
	var events, gaps, withdrawals, historyGaps, historyWithdrawals []Event
	lookback := shadowLookback(options.Since)
	historyLookback := options.Since.Add(-bandwidthHistoryLifetime - logarchive.SweepInterval)
	err = readReplayArchive(archive, func(r logarchive.Record, source string) error {
		if !r.ReceivedAt.Before(options.Until) {
			return nil
		}
		if r.Kind == "gap" && !r.ReceivedAt.Before(historyLookback) {
			e, err := finish(Event{SchemaVersion: SchemaVersion, Event: "gap", At: r.ReceivedAt,
				TimeBasis: "received", Reason: fmt.Sprintf("%s; count=%d", r.Reason, r.Count)}, r.ReceivedAt, source)
			if err != nil {
				return err
			}
			e.ID = digest([]string{source, e.Event, e.OriginalAt})
			historyGaps = append(historyGaps, e)
			if !r.ReceivedAt.Before(lookback) {
				gaps = append(gaps, e)
			}
			if !r.ReceivedAt.Before(options.Since) {
				out.ArchiveGaps++
			}
		}
		if r.Kind != "log" || !(strings.Contains(r.Message, TrafficPrefix) || strings.Contains(r.Message, ExternalRewardPrefix)) {
			return nil
		}
		e, err := Parse(r.Message, r.ReceivedAt, source, "")
		if err != nil {
			return err
		}
		if e != nil && e.Traffic != nil {
			events = append(events, *e)
		}
		if e != nil && e.Revocation != nil {
			if shadowSourceInRange(e.At, lookback, options.Until) {
				withdrawals = append(withdrawals, *e)
			}
			if shadowSourceInRange(e.At, historyLookback, options.Until) || e.Revocation.Until.After(historyLookback) {
				historyWithdrawals = append(historyWithdrawals, *e)
			}
		}
		return nil
	})
	if err != nil {
		return out, err
	}
	filter := options.Filter
	filter.Since, filter.Until = options.Since, options.Until
	historyTraffic, err := uniqueShadowTraffic(selectShadowTrafficFrom(events, historyLookback, options.Until, options.Until))
	if err != nil {
		return out, err
	}
	out.RecordedReference, err = replayRewardsWithTraffic(archive, inputsDir, ReplayOptions{Since: options.Since, Until: options.Until, IncludeRows: true}, events)
	if err != nil {
		return out, err
	}
	events = selectShadowTraffic(historyTraffic, filter, options.Until)
	out.TrafficParts = len(events)
	bandwidthReplay := newBandwidthReplay(historyTraffic, historyGaps, historyWithdrawals, out.RecordedReference.Rows, filter, options.IncludeFrames)
	var history shadowHistory
	index := 0
	var received []Event
	for tick := options.Since; ; {
		for index < len(events) && !events[index].ReceivedAt.After(tick) {
			received = append(received, events[index])
			index++
		}
		// Freshness expires independently of report history. Retain received
		// evidence throughout the requested interval so a frame and Query at
		// that clock agree on historical demonstrations as well as fresh ones.
		frame, err := buildShadowQuality(received, gaps, withdrawals, in, filter, tick)
		if err != nil {
			return out, err
		}
		bandwidthReplay.addFrame(frame, in, filter)
		frame.Changes = history.update(frame)
		out.SnapshotCount++
		out.Last = frame
		if options.IncludeFrames {
			out.Frames = append(out.Frames, frame)
		}
		if tick.Equal(options.Until) {
			break
		}
		tick = tick.Add(logarchive.SweepInterval)
		if tick.After(options.Until) {
			tick = options.Until
		}
	}
	out.BandwidthComparison = bandwidthReplay.report
	out.ScoreComparison, err = compareCapabilityReplay(events, gaps, withdrawals, in, filter, out.RecordedReference.Rows, options.IncludeFrames)
	if !options.IncludeFrames {
		out.RecordedReference.Rows = nil
		out.RecordedReference.AuditSnapshots = nil
		out.RecordedReference.SelectionOutcomes.Rows = nil
		out.RecordedReference.OrdinaryFallbacks = nil
		if g := out.RecordedReference.SelectionGroups; g != nil {
			g.Proofs = nil
		}
	}
	return out, err
}

func shadowLookback(since time.Time) time.Time {
	if since.IsZero() {
		return time.Time{}
	}
	return since.Add(-smartexternal.Lifetime - logarchive.SweepInterval)
}

func shadowSourceInRange(at, since, until time.Time) bool {
	return (since.IsZero() || !at.Before(since)) && (until.IsZero() || at.Before(until))
}

// Match the store's source-time traffic index, retaining the entire batch even
// when an earlier part arrived before the lookback receipt boundary. Availability
// is checked separately at each evaluation clock, never inferred from membership.
func selectShadowTraffic(events []Event, filter Filter, now time.Time) []Event {
	return selectShadowTrafficFrom(events, shadowLookback(filter.Since), filter.Until, now)
}

func shadowBatchKey(e Event) string {
	return digest([]any{e.CoreVersion, e.Traffic.RuntimeID, e.Traffic.BatchSequence})
}

func selectShadowTrafficFrom(events []Event, since, until, now time.Time) []Event {
	selected := map[string]bool{}
	visible := make([]Event, 0, len(events))
	for _, e := range events {
		if e.Traffic == nil || e.ReceivedAt.After(now) || e.At.After(now) || !until.IsZero() && !e.ReceivedAt.Before(until) {
			continue
		}
		visible = append(visible, e)
		key := shadowBatchKey(e)
		if shadowSourceInRange(e.At, since, until) {
			selected[key] = true
		}
		for _, w := range e.Traffic.Windows {
			if !w.At.After(now) && shadowSourceInRange(w.At, since, until) {
				selected[key] = true
			}
		}
	}
	out := make([]Event, 0, len(events))
	for _, e := range visible {
		if selected[shadowBatchKey(e)] {
			out = append(out, e)
		}
	}
	return out
}

type shadowHistory struct {
	at        time.Time
	delivery  map[string]ShadowDelivery
	tasks     map[string]ShadowTask
	penalties map[string]ShadowPenalty
	scores    map[string]CapabilityScore
}

func proofID(p *DeliveryProof) string {
	if p == nil {
		return ""
	}
	return p.ID
}

func (h *shadowHistory) update(frame ShadowQuality) []ShadowChange {
	changes := []ShadowChange{}
	scores := map[string]CapabilityScore{}
	for _, row := range frame.CapabilityScoring.Rows {
		scores[row.ID] = row
		old, ok := h.scores[row.ID]
		if ok && old.NetPoints == row.NetPoints && digest(old.Evidence) == digest(row.Evidence) {
			continue
		}
		change := ShadowChange{ID: row.ID, Kind: "capability_score", CurrentPoints: &row.NetPoints, Reasons: []string{}}
		if !ok {
			change.Reasons = append(change.Reasons, "first_capability_assessment")
		} else {
			change.PreviousPoints = &old.NetPoints
			before, after := []string{}, []string{}
			for _, v := range old.Roles {
				before = append(before, v.SelectedEvidenceIDs...)
			}
			for _, v := range row.Roles {
				after = append(after, v.SelectedEvidenceIDs...)
			}
			if digest(before) != digest(after) {
				change.Reasons = append(change.Reasons, "qualified_evidence_selection_changed")
			} else if old.NetPoints != row.NetPoints {
				change.Reasons = append(change.Reasons, "freshness_decay")
			}
			if row.EvidenceConsidered != old.EvidenceConsidered {
				change.Reasons = append(change.Reasons, "evidence_arrived_or_left_retained_input")
			}
		}
		for _, p := range row.Evidence {
			if len(p.InvalidatedBy) > 0 {
				change.Reasons = append(change.Reasons, "confirmed_degradation_invalidated_old_proof")
				change.WithdrawalIDs = append(change.WithdrawalIDs, p.InvalidatedBy...)
			}
			if p.State == "expired" {
				change.Reasons = append(change.Reasons, "role_evidence_expired")
			}
		}
		if len(change.Reasons) == 0 {
			change.Reasons = append(change.Reasons, "evidence_freshness_or_qualification_changed")
		}
		change.Reasons = sortedUnique(change.Reasons)
		change.WithdrawalIDs = sortedUnique(change.WithdrawalIDs)
		changes = append(changes, change)
	}
	for id, old := range h.scores {
		if _, ok := scores[id]; !ok {
			zero := 0.0
			changes = append(changes, ShadowChange{ID: id, Kind: "capability_score", PreviousPoints: &old.NetPoints, CurrentPoints: &zero, Removed: true, Reasons: []string{"scope_no_longer_in_retained_shadow_input"}})
		}
	}
	delivery, tasks, penalties := map[string]ShadowDelivery{}, map[string]ShadowTask{}, map[string]ShadowPenalty{}
	for _, row := range frame.Delivery {
		delivery[row.ID] = row
		change := ShadowChange{ID: row.ID, Kind: "delivery", Reasons: []string{}}
		old, ok := h.delivery[row.ID]
		if !ok {
			change.Reasons = append(change.Reasons, "first_scope_observation")
		} else {
			for i, c := range row.Curves {
				if i >= len(old.Curves) {
					change.Reasons = append(change.Reasons, "delivery_curve_became_available")
					continue
				}
				p := old.Curves[i]
				if proofID(p.FreshBest) != proofID(c.FreshBest) {
					if p.FreshBest != nil {
						proof := smartexternal.Entry{SourceIP: row.SourceIP, Network: row.Network, AddressFamily: row.AddressFamily, Chains: row.Chains, Hosts: p.FreshBest.Hosts, EvidenceStart: p.FreshBest.Start}
						for _, e := range frame.Withdrawals {
							if e.RuntimeID == row.RuntimeID && e.ConfigurationID == row.ConfigurationID && e.CoreVersion == row.CoreVersion && smartexternal.Invalidated(proof, *e.Revocation, frame.AsOf) {
								change.Reasons = append(change.Reasons, "delivery_evidence_withdrawn")
								change.WithdrawalIDs = append(change.WithdrawalIDs, e.ID)
							}
						}
					}
					if p.FreshBest != nil && !frame.AsOf.Before(p.FreshBest.ExpiresAt) {
						change.Reasons = append(change.Reasons, "delivery_evidence_expired")
					}
					if c.FreshBest != nil {
						reason := "new_delivery_demonstration"
						if c.FreshBest.At.Before(h.at) {
							reason = "late_arriving_or_reselected_delivery_demonstration"
						}
						change.Reasons = append(change.Reasons, reason)
					}
				} else if c.FreshBest != nil && c.FreshBest.FreshMBPerSecond != p.FreshBest.FreshMBPerSecond {
					change.Reasons = append(change.Reasons, "freshness_decay")
				}
			}
		}
		if len(change.Reasons) > 0 {
			change.Reasons = sortedUnique(change.Reasons)
			change.WithdrawalIDs = sortedUnique(change.WithdrawalIDs)
			changes = append(changes, change)
		}
	}
	for _, row := range frame.Tasks {
		tasks[row.ID] = row
		change := ShadowChange{ID: row.ID, Kind: "task", Reasons: []string{}}
		old, ok := h.tasks[row.ID]
		if !ok {
			change.Reasons = append(change.Reasons, "new_task_evidence")
		} else {
			if demandFingerprint(old.Evidence) != demandFingerprint(row.Evidence) {
				change.Reasons = append(change.Reasons, "task_evidence_updated")
			}
			if old.State != row.State {
				change.Reasons = append(change.Reasons, "task_assessment_changed")
			}
			if old.FinalOutcome != row.FinalOutcome {
				change.Reasons = append(change.Reasons, "final_completion_observation_changed")
			}
			if old.Freshness.Factor > 0 && row.Freshness.Factor == 0 {
				change.Reasons = append(change.Reasons, "task_evidence_expired")
			} else if old.Freshness.Factor != row.Freshness.Factor {
				change.Reasons = append(change.Reasons, "freshness_decay")
			}
		}
		if len(change.Reasons) > 0 {
			changes = append(changes, change)
		}
	}
	for _, row := range frame.Penalties {
		penalties[row.ID] = row
		change := ShadowChange{ID: row.ID, Kind: "penalty_scope", Reasons: []string{}}
		old, ok := h.penalties[row.ID]
		if !ok {
			change.Reasons = append(change.Reasons, "first_task_scope_observation")
		} else {
			if digest(old.TaskIDs) != digest(row.TaskIDs) {
				change.Reasons = append(change.Reasons, "observed_task_set_changed")
			}
			if old.ExpiredTasks != row.ExpiredTasks {
				change.Reasons = append(change.Reasons, "expiry_changed_assessed_task_denominator_not_new_failure")
			}
			if old.ValidAssessedTasks != row.ValidAssessedTasks || old.DeadlineShortfalls != row.DeadlineShortfalls || old.TargetsMet != row.TargetsMet {
				change.Reasons = append(change.Reasons, "observed_task_outcomes_changed")
			}
			if digest(old.FreshMeanPenalty) != digest(row.FreshMeanPenalty) && len(change.Reasons) == 0 {
				change.Reasons = append(change.Reasons, "freshness_decay")
			}
		}
		if len(change.Reasons) > 0 {
			changes = append(changes, change)
		}
	}
	for id, old := range h.delivery {
		if _, ok := delivery[id]; !ok {
			reasons := []string{"scope_no_longer_in_retained_shadow_input"}
			for _, c := range old.Curves {
				if c.FreshBest != nil && !frame.AsOf.Before(c.FreshBest.ExpiresAt) {
					reasons = append(reasons, "delivery_evidence_expired")
					break
				}
			}
			changes = append(changes, ShadowChange{ID: id, Kind: "delivery", Reasons: reasons, Removed: true})
		}
	}
	sort.Slice(changes, func(i, j int) bool { return changes[i].Kind+changes[i].ID < changes[j].Kind+changes[j].ID })
	h.at, h.delivery, h.tasks, h.penalties = frame.AsOf, delivery, tasks, penalties
	h.scores = scores
	return changes
}

func queryShadowQuality(s *store, dir string, f Filter, now time.Time) (ShadowQuality, error) {
	in, err := loadShadowInputs(dir)
	if err != nil {
		return ShadowQuality{}, err
	}
	var events, gaps, withdrawals []Event
	since := shadowLookback(f.Since)
	if err := s.visitTraffic(since, f.Until, func(parts []Event) error { events = append(events, parts...); return nil }); err != nil {
		return ShadowQuality{}, err
	}
	if err := s.visitStatus(func(e Event) error {
		if e.Event == "gap" {
			gaps = append(gaps, e)
		}
		return nil
	}); err != nil {
		return ShadowQuality{}, err
	}
	if err := s.visit(since, f.Until, func(e Event) error {
		if e.Revocation != nil {
			withdrawals = append(withdrawals, e)
		}
		return nil
	}); err != nil {
		return ShadowQuality{}, err
	}
	if !f.Until.IsZero() && f.Until.Before(now) {
		now = f.Until
	}
	events, err = uniqueShadowTraffic(selectShadowTraffic(events, f, now))
	if err != nil {
		return ShadowQuality{}, err
	}
	return buildShadowQuality(events, gaps, withdrawals, in, f, now)
}
