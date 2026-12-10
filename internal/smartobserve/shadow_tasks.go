package smartobserve

import (
	"errors"
	"fmt"
	"sort"
	"time"
)

type ShadowTask struct {
	ID                       string           `json:"id"`
	Evidence                 DeliveryDemand   `json:"evidence"`
	SupportingEvidence       []DeliveryDemand `json:"supporting_evidence"`
	LookbackOnly             bool             `json:"lookback_only"`
	Role                     HostRoleMatch    `json:"host_role"`
	State                    string           `json:"state"`
	Reasons                  []string         `json:"reasons"`
	EvidenceAt               time.Time        `json:"evidence_at,omitzero"`
	Freshness                RewardFreshness  `json:"freshness"`
	ExpiresAt                time.Time        `json:"expires_at,omitzero"`
	MissingContentBytes      *int64           `json:"missing_content_bytes"`
	OutcomeDeficitFraction   *float64         `json:"outcome_deficit_fraction"`
	ShadowPenaltyFraction    *float64         `json:"shadow_penalty_fraction"`
	FreshShadowPenalty       *float64         `json:"fresh_shadow_penalty_fraction"`
	PathAttributionConfirmed bool             `json:"path_attribution_confirmed"`
	FinalOutcome             string           `json:"final_outcome"`
	FinalElapsed             string           `json:"final_elapsed,omitempty"`
	DeadlineOverrun          string           `json:"deadline_overrun,omitempty"`
}

type ShadowPenalty struct {
	ID string `json:"id"`
	DeliveryScope
	Role                   string   `json:"role"`
	SourceKind             string   `json:"source_kind"`
	Coverage               string   `json:"coverage"`
	ValidAssessedTasks     int      `json:"valid_assessed_tasks"`
	DeadlineShortfalls     int      `json:"deadline_shortfalls"`
	TargetsMet             int      `json:"targets_met"`
	UnknownTasks           int      `json:"unknown_tasks"`
	ExpiredTasks           int      `json:"expired_tasks"`
	MeanObservedDeficit    *float64 `json:"mean_observed_deficit_fraction"`
	FreshMeanPenalty       *float64 `json:"fresh_mean_shadow_penalty_fraction"`
	ApplicationFailureRate *float64 `json:"application_failure_rate"`
	TaskIDs                []string `json:"task_ids"`
	Reasons                []string `json:"reasons"`
}

func hasDemandBasis(b DemandBasis, kinds ...string) bool {
	if b.Reference == "" {
		return false
	}
	for _, k := range kinds {
		if b.Kind == k {
			return true
		}
	}
	return false
}

func demandFingerprint(d DeliveryDemand) string {
	d.ReceivedAt = time.Time{}
	return digest(d)
}

// An issuer's task is one target, not one row per retry, window or receipt.
// Cross-path outcomes remain unassigned unless the external evidence really
// attests to a single path; retries cannot charge every visited chain.
type shadowDemandHistory struct {
	merged  DeliveryDemand
	records []DeliveryDemand
}

func latestShadowDemands(records []DeliveryDemand, now, until time.Time) ([]shadowDemandHistory, error) {
	groups := map[string][]DeliveryDemand{}
	for _, d := range records {
		if d.ObservedAt.After(now) || d.ReceivedAt.After(now) || !until.IsZero() && !d.ReceivedAt.Before(until) {
			continue
		}
		groups[d.key()] = append(groups[d.key()], d)
	}
	keys := make([]string, 0, len(groups))
	for k := range groups {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]shadowDemandHistory, 0, len(keys))
	for _, k := range keys {
		rows := groups[k]
		sort.Slice(rows, func(i, j int) bool {
			if !rows[i].ObservedAt.Equal(rows[j].ObservedAt) {
				return rows[i].ObservedAt.Before(rows[j].ObservedAt)
			}
			return rows[i].ReceivedAt.Before(rows[j].ReceivedAt)
		})
		var target *int64
		var targetBasis, demandBasis, deadlineBasis, progressBasis DemandBasis
		var deadlineBytes, finalBytes *int64
		var completed *time.Time
		var retries *uint64
		var path *DeliveryDemand
		deadlineDemand := "unknown"
		history := []DeliveryDemand{}
		for _, d := range rows {
			if d.targetKey() != rows[0].targetKey() {
				return nil, fmt.Errorf("task %s changed its original target or deadline", d.TaskID)
			}
			if len(history) > 0 && history[len(history)-1].ObservedAt.Equal(d.ObservedAt) {
				if demandFingerprint(history[len(history)-1]) != demandFingerprint(d) {
					return nil, fmt.Errorf("conflicting task evidence for %s at %s", d.TaskID, d.ObservedAt)
				}
				continue
			}
			history = append(history, d)
			if d.ExpectedContentBytes != nil {
				if target != nil && *target != *d.ExpectedContentBytes {
					return nil, fmt.Errorf("task %s changed its expected content target", d.TaskID)
				}
				target = d.ExpectedContentBytes
				if hasDemandBasis(d.ExpectedBasis, "application", "endpoint", "operator_goal") {
					targetBasis = d.ExpectedBasis
				}
			}
			if hasDemandBasis(d.DemandBasis, "application", "endpoint", "operator_observation") {
				demandBasis = d.DemandBasis
			}
			if !d.ObservedAt.Before(d.Deadline) && d.DemandAtDeadline != "unknown" && hasDemandBasis(d.DeadlineDemandBasis, "application", "endpoint", "operator_observation") {
				if deadlineDemand != "unknown" && deadlineDemand != d.DemandAtDeadline {
					return nil, fmt.Errorf("task %s has contradictory deadline demand", d.TaskID)
				}
				deadlineDemand = d.DemandAtDeadline
				deadlineBasis = d.DeadlineDemandBasis
			}
			if hasDemandBasis(d.ProgressBasis, "application_content", "endpoint_content", "verified_content") {
				if d.ContentBytesByDeadline != nil {
					if deadlineBytes != nil && *deadlineBytes != *d.ContentBytesByDeadline {
						return nil, fmt.Errorf("task %s changed its established deadline progress", d.TaskID)
					}
					deadlineBytes, progressBasis = d.ContentBytesByDeadline, d.ProgressBasis
				}
				if d.FinalContentBytes != nil {
					if finalBytes != nil && *d.FinalContentBytes < *finalBytes {
						return nil, fmt.Errorf("task %s regressed deduplicated final progress", d.TaskID)
					}
					finalBytes = d.FinalContentBytes
					if progressBasis.Kind == "" {
						progressBasis = d.ProgressBasis
					}
				}
			}
			if d.CompletedAt != nil {
				if completed != nil && !completed.Equal(*d.CompletedAt) {
					return nil, fmt.Errorf("task %s changed its completion time", d.TaskID)
				}
				completed = d.CompletedAt
			}
			if d.RetryCount != nil && (retries == nil || *d.RetryCount > *retries) {
				retries = d.RetryCount
			}
			if d.PathAttribution == "single_path_confirmed" && hasDemandBasis(d.PathBasis, "application", "endpoint", "operator_observation") && (!d.ObservedAt.Before(d.Deadline) || d.CompletedAt != nil) {
				if path != nil && path.Scope.key() != d.Scope.key() {
					return nil, errors.New("one task cannot be charged to multiple paths without task-to-attempt attribution")
				}
				copy := d
				path = &copy
			}
		}
		merged := history[len(history)-1]
		merged.ExpectedContentBytes, merged.ExpectedBasis = target, targetBasis
		merged.DemandBasis, merged.DemandAtDeadline = demandBasis, deadlineDemand
		merged.DeadlineDemandBasis = deadlineBasis
		// Only merge content-progress values with an evidenced content unit;
		// a later completion cannot promote old tracker bytes to content bytes.
		merged.ContentBytesByDeadline, merged.FinalContentBytes, merged.ProgressBasis = deadlineBytes, finalBytes, progressBasis
		merged.CompletedAt, merged.RetryCount = completed, retries
		for _, e := range history {
			if e.ReceivedAt.After(merged.ReceivedAt) {
				merged.ReceivedAt = e.ReceivedAt
			}
		}
		if path != nil {
			merged.Scope, merged.PathAttribution, merged.PathBasis = path.Scope, path.PathAttribution, path.PathBasis
		} else {
			merged.PathAttribution = "unknown"
		}
		if err := validateDeliveryDemand(&merged); err != nil {
			return nil, fmt.Errorf("task %s: %w", merged.TaskID, err)
		}
		out = append(out, shadowDemandHistory{merged: merged, records: history})
	}
	return out, nil
}

func assessShadowTask(d DeliveryDemand, roles HostRolePolicy, now time.Time) ShadowTask {
	t := ShadowTask{ID: d.key(), Evidence: d, Role: roles.match(d.Host), State: "unknown_demand", Reasons: []string{}, FinalOutcome: "unknown"}
	knownTarget := d.ExpectedContentBytes != nil && hasDemandBasis(d.ExpectedBasis, "application", "endpoint", "operator_goal")
	knownDemand := hasDemandBasis(d.DemandBasis, "application", "endpoint", "operator_observation")
	knownDeadlineDemand := hasDemandBasis(d.DeadlineDemandBasis, "application", "endpoint", "operator_observation")
	contentProgress := hasDemandBasis(d.ProgressBasis, "application_content", "endpoint_content", "verified_content")
	t.PathAttributionConfirmed = d.PathAttribution == "single_path_confirmed" && hasDemandBasis(d.PathBasis, "application", "endpoint", "operator_observation")
	if !knownTarget {
		t.Reasons = append(t.Reasons, "missing_evidenced_content_target")
	}
	if !knownDemand {
		t.Reasons = append(t.Reasons, "missing_evidenced_original_demand")
	}
	if !contentProgress {
		t.Reasons = append(t.Reasons, "missing_deduplicated_content_progress")
	}
	if !t.PathAttributionConfirmed {
		t.Reasons = append(t.Reasons, "path_attribution_unknown")
	}
	if d.CompletedAt != nil {
		t.FinalElapsed = d.CompletedAt.Sub(d.StartedAt).String()
		if knownTarget && contentProgress && d.FinalContentBytes != nil && *d.FinalContentBytes >= *d.ExpectedContentBytes {
			t.FinalOutcome = "completed_by_deadline"
			if d.CompletedAt.After(d.Deadline) {
				t.FinalOutcome = "late_completed"
				t.DeadlineOverrun = d.CompletedAt.Sub(d.Deadline).String()
			}
		}
	}
	var delivered *int64
	if knownTarget && knownDemand && contentProgress {
		if d.ContentBytesByDeadline != nil {
			delivered = d.ContentBytesByDeadline
			t.EvidenceAt = d.Deadline
		} else if t.FinalOutcome == "completed_by_deadline" {
			// A task completed early is a real zero-deficit observation even
			// when it no longer needs data at its later deadline.
			delivered, t.EvidenceAt = d.FinalContentBytes, *d.CompletedAt
		}
	}
	if delivered != nil {
		missing := max(int64(0), *d.ExpectedContentBytes-*delivered)
		if missing == 0 || d.DemandAtDeadline == "confirmed_active" && knownDeadlineDemand {
			deficit := float64(missing) / float64(*d.ExpectedContentBytes)
			t.MissingContentBytes, t.OutcomeDeficitFraction = &missing, &deficit
			t.State = "target_met_by_deadline"
			if missing > 0 {
				t.State = "deadline_shortfall"
			}
			t.Reasons = append(t.Reasons, t.State)
			t.Freshness, t.ExpiresAt = deliveryFreshness(t.EvidenceAt, now)
			if t.PathAttributionConfirmed {
				penalty := -deficit
				fresh := penalty * t.Freshness.Factor
				t.ShadowPenaltyFraction, t.FreshShadowPenalty = &penalty, &fresh
			}
			if t.Freshness.Factor == 0 {
				t.Reasons = append(t.Reasons, "task_evidence_expired")
			}
		} else {
			t.Reasons = append(t.Reasons, "remaining_demand_at_deadline_not_confirmed")
			if !knownDeadlineDemand {
				t.Reasons = append(t.Reasons, "missing_deadline_demand_evidence")
			}
		}
	} else if knownTarget && knownDemand && now.Before(d.Deadline) {
		t.State = "pending_deadline"
		t.Reasons = append(t.Reasons, "deadline_not_yet_observed")
	} else {
		t.Reasons = append(t.Reasons, "deadline_delivery_unknown")
	}
	if t.FinalOutcome == "late_completed" {
		t.Reasons = append(t.Reasons, "late_completion_does_not_erase_deadline_shortfall")
	}
	return t
}

func shadowTasks(in shadowInputs, f Filter, now time.Time) ([]ShadowTask, []ShadowPenalty, error) {
	records, err := latestShadowDemands(in.demands, now, f.Until)
	if err != nil {
		return nil, nil, err
	}
	tasks := []ShadowTask{}
	groups := map[string]*ShadowPenalty{}
	rawSums, freshSums := map[string]float64{}, map[string]float64{}
	for _, history := range records {
		d := history.merged
		if !scopeMatchesFilter(d.Scope, d.Host, f) || !f.Until.IsZero() && !d.StartedAt.Before(f.Until) {
			continue
		}
		t := assessShadowTask(d, in.roles, now)
		t.SupportingEvidence = history.records
		t.LookbackOnly = !f.Since.IsZero() && t.EvidenceAt.Before(f.Since)
		tasks = append(tasks, t)
		// Keep the task result visible, but do not attribute even a zero to
		// the last observed chain of an unassigned end-to-end task.
		if !t.PathAttributionConfirmed {
			continue
		}
		id := digest([]any{d.Scope, t.Role.Role, in.roleHash})
		g := groups[id]
		if g == nil {
			g = &ShadowPenalty{ID: id, DeliveryScope: d.Scope, Role: t.Role.Role, SourceKind: sourceKind(d.Scope.SourceIP), Coverage: "provided_task_evidence_only_not_all_application_tasks", TaskIDs: []string{}, Reasons: []string{}}
			groups[id] = g
		}
		g.TaskIDs = append(g.TaskIDs, t.ID)
		if t.ShadowPenaltyFraction == nil {
			g.UnknownTasks++
			continue
		}
		if t.Freshness.Factor == 0 {
			g.ExpiredTasks++
			continue
		}
		g.ValidAssessedTasks++
		if *t.OutcomeDeficitFraction > 0 {
			g.DeadlineShortfalls++
		} else {
			g.TargetsMet++
		}
		rawSums[id] += *t.OutcomeDeficitFraction
		freshSums[id] += *t.FreshShadowPenalty
	}
	ids := make([]string, 0, len(groups))
	for id := range groups {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	penalties := make([]ShadowPenalty, 0, len(ids))
	for _, id := range ids {
		g := groups[id]
		if g.ValidAssessedTasks > 0 {
			raw := rawSums[id] / float64(g.ValidAssessedTasks)
			fresh := freshSums[id] / float64(g.ValidAssessedTasks)
			g.MeanObservedDeficit, g.FreshMeanPenalty = &raw, &fresh
			g.Reasons = append(g.Reasons, "mean_over_valid_observed_tasks_not_freshness_normalized")
		} else {
			g.Reasons = append(g.Reasons, "no_fresh_assessable_tasks")
		}
		penalties = append(penalties, *g)
	}
	return tasks, penalties, nil
}
