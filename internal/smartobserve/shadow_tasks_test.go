package smartobserve

import (
	"math"
	"reflect"
	"strings"
	"testing"
	"time"

	"localclash/internal/smartexternal"
)

func shadowInt(n int64) *int64 { return &n }

func shadowDemand(id string, deadline time.Time) DeliveryDemand {
	return DeliveryDemand{SchemaVersion: 1, Reporter: "endpoint-test", TaskID: id,
		Scope: DeliveryScope{Identity: smartexternal.Identity{RuntimeID: "runtime", ConfigurationID: "configuration", CoreVersion: "test-core"}, SourceIP: "192.0.2.1", Service: "githubusercontent.com", Network: "tcp", AddressFamily: "ipv4", Chains: []string{"exit", "smart"}},
		Host:  "release-assets.githubusercontent.com", StartedAt: deadline.Add(-30 * time.Second), Deadline: deadline, ObservedAt: deadline.Add(time.Second), ReceivedAt: deadline.Add(time.Second),
		ExpectedContentBytes: shadowInt(100), ExpectedBasis: DemandBasis{Kind: "endpoint", Reference: "object-size"}, DemandBasis: DemandBasis{Kind: "application", Reference: "active-download"}, DeadlineDemandBasis: DemandBasis{Kind: "application", Reference: "still-needed-at-deadline"}, DemandAtDeadline: "confirmed_active",
		ContentBytesByDeadline: shadowInt(20), ProgressBasis: DemandBasis{Kind: "endpoint_content", Reference: "deduplicated-progress"}, PathAttribution: "single_path_confirmed", PathBasis: DemandBasis{Kind: "endpoint", Reference: "one-path-task"}}
}

func TestShadowPenaltyNeedsDemandContentAndPathEvidence(t *testing.T) {
	deadline := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name                    string
		alter                   func(*DeliveryDemand)
		outcomeKnown, pathKnown bool
	}{
		{"confirmed", func(*DeliveryDemand) {}, true, true},
		{"host_only", func(d *DeliveryDemand) { d.DemandBasis = DemandBasis{} }, false, true},
		{"router_payload_is_not_content", func(d *DeliveryDemand) { d.ProgressBasis.Kind = "tracker_payload" }, false, true},
		{"cancelled_or_paused", func(d *DeliveryDemand) { d.DemandAtDeadline = "not_required" }, false, true},
		{"unknown_deadline_demand", func(d *DeliveryDemand) { d.DemandAtDeadline = "unknown" }, false, true},
		{"deadline_demand_without_evidence", func(d *DeliveryDemand) { d.DeadlineDemandBasis = DemandBasis{} }, false, true},
		{"unknown_target", func(d *DeliveryDemand) { d.ExpectedContentBytes = nil }, false, true},
		{"unknown_path", func(d *DeliveryDemand) { d.PathAttribution = "unknown" }, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := shadowDemand("task", deadline)
			tc.alter(&d)
			row := assessShadowTask(d, defaultHostRoles(), deadline.Add(20*time.Minute))
			if (row.OutcomeDeficitFraction != nil) != tc.outcomeKnown || row.PathAttributionConfirmed != tc.pathKnown {
				t.Fatal(row)
			}
			if tc.outcomeKnown && tc.pathKnown {
				if row.MissingContentBytes == nil || *row.MissingContentBytes != 80 || math.Abs(*row.ShadowPenaltyFraction+0.8) > 1e-12 || math.Abs(*row.FreshShadowPenalty+0.4) > 1e-12 {
					t.Fatal(row)
				}
			} else if row.ShadowPenaltyFraction != nil {
				t.Fatal("inferred path penalty", row)
			}
		})
	}
}

func TestShadowEarlySuccessCountsAndFreshnessDoesNotCancelOutOfMean(t *testing.T) {
	in := shadowTestInputs(t)
	deadline := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
	failure := shadowDemand("miss", deadline)
	success := shadowDemand("met", deadline)
	completed := deadline.Add(-10 * time.Second)
	success.CompletedAt = &completed
	success.FinalContentBytes = shadowInt(100)
	success.ContentBytesByDeadline = nil
	success.DemandAtDeadline = "not_required"
	success.ObservedAt = completed.Add(time.Second)
	success.ReceivedAt = success.ObservedAt
	in.demands = []DeliveryDemand{failure, success}
	tasks, penalties, err := shadowTasks(in, Filter{}, deadline.Add(20*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 2 || len(penalties) != 1 {
		t.Fatal(tasks, penalties)
	}
	p := penalties[0]
	if p.ValidAssessedTasks != 2 || p.TargetsMet != 1 || p.DeadlineShortfalls != 1 || p.ApplicationFailureRate != nil || math.Abs(*p.FreshMeanPenalty+0.2) > 1e-12 {
		t.Fatalf("success excluded or freshness normalized away: %+v", p)
	}
	_, penalties, err = shadowTasks(in, Filter{}, deadline.Add(33*time.Minute))
	if err != nil || penalties[0].FreshMeanPenalty != nil || penalties[0].ExpiredTasks != 2 {
		t.Fatal("expired tasks became healthy zeros", penalties, err)
	}
}

func TestShadowLateCompletionPreservesDeadlineFactsAndOriginalExpiry(t *testing.T) {
	in := shadowTestInputs(t)
	deadline := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
	first := shadowDemand("task", deadline)
	late := first
	late.ObservedAt = deadline.Add(time.Minute)
	late.ReceivedAt = late.ObservedAt
	late.ExpectedContentBytes = nil
	late.ExpectedBasis = DemandBasis{}
	late.ContentBytesByDeadline = nil
	late.DemandBasis = DemandBasis{}
	late.DemandAtDeadline = "unknown"
	late.PathAttribution = "unknown"
	late.PathBasis = DemandBasis{}
	completed := deadline.Add(45 * time.Second)
	late.CompletedAt = &completed
	late.FinalContentBytes = shadowInt(100)
	retries := uint64(1)
	late.RetryCount = &retries
	in.demands = []DeliveryDemand{late, first, first}
	tasks, p, err := shadowTasks(in, Filter{}, deadline.Add(20*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 1 || tasks[0].State != "deadline_shortfall" || tasks[0].FinalOutcome != "late_completed" || len(tasks[0].SupportingEvidence) != 2 || *tasks[0].MissingContentBytes != 80 || *tasks[0].ShadowPenaltyFraction != -0.8 || !tasks[0].ExpiresAt.Equal(deadline.Add(33*time.Minute)) || p[0].ValidAssessedTasks != 1 {
		t.Fatal(tasks, p)
	}
	in.demands = []DeliveryDemand{first, late}
	again, _, err := shadowTasks(in, Filter{}, deadline.Add(20*time.Minute))
	if err != nil || !reflect.DeepEqual(tasks, again) {
		t.Fatal("file order changed task outcome", err)
	}
	late.ContentBytesByDeadline = shadowInt(100)
	in.demands = []DeliveryDemand{first, late}
	if _, _, err := shadowTasks(in, Filter{}, deadline.Add(20*time.Minute)); err == nil {
		t.Fatal("late success rewrote established deadline shortfall")
	}
}

func TestShadowTaskHistoryCannotBypassImmutableTargetOrPathThroughUnknownUpdate(t *testing.T) {
	deadline := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
	for _, kind := range []string{"target", "path"} {
		t.Run(kind, func(t *testing.T) {
			in := shadowTestInputs(t)
			a := shadowDemand("task", deadline)
			b, c := a, a
			b.ObservedAt = deadline.Add(2 * time.Second)
			b.ReceivedAt = b.ObservedAt
			b.ExpectedContentBytes = nil
			b.PathAttribution = "unknown"
			c.ObservedAt = deadline.Add(3 * time.Second)
			c.ReceivedAt = c.ObservedAt
			if kind == "target" {
				c.ExpectedContentBytes = shadowInt(200)
			} else {
				c.Scope.Chains = []string{"other-exit", "smart"}
			}
			in.demands = []DeliveryDemand{c, a, b}
			if _, _, err := shadowTasks(in, Filter{}, deadline.Add(time.Minute)); err == nil {
				t.Fatal("unknown middle update erased established fact")
			}
		})
	}
}

func TestShadowTaskLookbackCutoffAndExpiryChangeReasons(t *testing.T) {
	in := shadowTestInputs(t)
	deadline := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
	a := shadowDemand("miss", deadline)
	b := shadowDemand("met", deadline)
	done := deadline.Add(-10 * time.Second)
	b.CompletedAt = &done
	b.FinalContentBytes = shadowInt(100)
	b.ContentBytesByDeadline = nil
	b.DemandAtDeadline = "not_required"
	b.ObservedAt = done
	b.ReceivedAt = done
	in.demands = []DeliveryDemand{a, b}
	rows, p, err := shadowTasks(in, Filter{Since: deadline.Add(time.Minute)}, deadline.Add(20*time.Minute))
	if err != nil || len(rows) != 2 || !rows[0].LookbackOnly || p[0].ValidAssessedTasks != 2 {
		t.Fatal(rows, p, err)
	}
	cut := a.ReceivedAt
	rows, _, err = shadowTasks(in, Filter{Until: cut}, cut)
	if err != nil || len(rows) != 1 {
		t.Fatal("received==until was included", rows, err)
	}
	h := new(shadowHistory)
	q1, err := buildShadowQuality(nil, nil, nil, in, Filter{}, deadline.Add(33*time.Minute-11*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	h.update(q1)
	q2, err := buildShadowQuality(nil, nil, nil, in, Filter{}, deadline.Add(33*time.Minute-9*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	changes := h.update(q2)
	found := false
	for _, c := range changes {
		for _, r := range c.Reasons {
			found = found || strings.Contains(r, "expiry_changed_assessed_task_denominator")
		}
	}
	if !found || q2.Penalties[0].ValidAssessedTasks != 1 {
		t.Fatal("expiry-induced mean change misclassified", changes)
	}
}

func TestShadowOriginalDemandDoesNotProveDemandStillExistsAtDeadline(t *testing.T) {
	in := shadowTestInputs(t)
	deadline := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
	initial := shadowDemand("task", deadline)
	initial.ObservedAt = deadline.Add(-20 * time.Second)
	initial.ReceivedAt = initial.ObservedAt
	initial.ContentBytesByDeadline = nil
	initial.DemandAtDeadline = "unknown"
	initial.DeadlineDemandBasis = DemandBasis{}
	later := shadowDemand("task", deadline)
	later.DemandBasis = DemandBasis{}
	later.DeadlineDemandBasis = DemandBasis{}
	in.demands = []DeliveryDemand{initial, later}
	rows, penalties, err := shadowTasks(in, Filter{}, deadline.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].ShadowPenaltyFraction != nil || rows[0].OutcomeDeficitFraction != nil || len(penalties) != 1 || penalties[0].ValidAssessedTasks != 0 {
		t.Fatal("original demand promoted an unproven deadline claim", rows, penalties)
	}
}

func TestShadowLateDeadlineFactsHaveTheirActualAvailabilityTime(t *testing.T) {
	in := shadowTestInputs(t)
	deadline := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
	first := shadowDemand("task", deadline)
	first.ReceivedAt = deadline.Add(time.Minute)
	last := shadowDemand("task", deadline)
	last.ContentBytesByDeadline = nil
	last.ObservedAt = deadline.Add(30 * time.Second)
	last.ReceivedAt = deadline.Add(40 * time.Second)
	done := deadline.Add(20 * time.Second)
	last.CompletedAt = &done
	last.FinalContentBytes = shadowInt(100)
	in.demands = []DeliveryDemand{last, first}
	before, _, err := shadowTasks(in, Filter{}, deadline.Add(45*time.Second))
	if err != nil || before[0].OutcomeDeficitFraction != nil {
		t.Fatal("future deadline evidence leaked", before, err)
	}
	after, _, err := shadowTasks(in, Filter{}, deadline.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if after[0].OutcomeDeficitFraction == nil || !after[0].Evidence.ReceivedAt.Equal(first.ReceivedAt) || after[0].State != "deadline_shortfall" {
		t.Fatal(after)
	}
}
