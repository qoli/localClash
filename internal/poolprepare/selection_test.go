package poolprepare

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"localclash/internal/capability"
	"localclash/internal/poolcontract"
)

type prefilterFunc func(context.Context, ProbeRequest) (ProbeReport, error)

func (f prefilterFunc) Probe(ctx context.Context, request ProbeRequest) (ProbeReport, error) {
	return f(ctx, request)
}

func TestAvailabilityPoolsShareSelectionPolicy(t *testing.T) {
	names := make([]string, 515)
	for i := range names {
		names[i] = fmt.Sprintf("exit-%03d", i)
	}
	for _, id := range []string{poolcontract.AutoCapability, poolcontract.SMTPCapability, poolcontract.BulkCapability} {
		for _, passed := range []int{0, 7, 8, 12, len(names)} {
			t.Run(fmt.Sprintf("%s/%d", id, passed), func(t *testing.T) {
				definition, err := definitionFor(id, Options{})
				if err != nil {
					t.Fatal(err)
				}
				stage := definition.Policy.Stages[len(definition.Policy.Stages)-1]
				definition.Prefilter = prefilterFunc(func(context.Context, ProbeRequest) (ProbeReport, error) {
					return ProbeReport{Stages: []ProbeStage{{ID: stage, Qualified: names[:passed], Measurements: capability.Result{
						Profile: id, Candidates: len(names), Probed: len(names), ObservedQualifiedCount: passed, UnavailableCount: len(names) - passed,
					}}}}, nil
				})
				result, err := runPrefilter(t.Context(), ProbeRequest{Names: names}, definition)
				if err != nil {
					t.Fatal(err)
				}
				want := names[:passed]
				selectedStage, fallback := stage, 0
				if passed < 8 {
					want, selectedStage, fallback = names, StageAll, len(names)-passed
				} else if definition.Policy.QualifiedLimit > 0 {
					want = want[:min(len(want), definition.Policy.QualifiedLimit)]
				}
				if !slices.Equal(result.Qualified, want) || result.Selection.Stage != selectedStage || result.Selection.FallbackCount != fallback ||
					result.ObservedQualifiedCount != passed || result.Selection.QualifiedCount != passed || result.RetainedCount != fallback {
					t.Fatalf("wrong admission/measurement separation: %+v / %+v", result, result.Selection)
				}
			})
		}
	}
}

func TestSelectionUsesConfiguredLevelOrderAndFloorBeforeLimit(t *testing.T) {
	names := []string{"a", "b", "c", "d", "e", "f", "g", "h", "i"}
	policy := SelectionPolicy{Stages: []string{StageEnhanced, StageBasic}, Minimum: 8, QualifiedLimit: 3, OnInsufficient: UseAll}
	report := ProbeReport{Stages: []ProbeStage{{ID: StageBasic, Qualified: names}, {ID: StageEnhanced, Qualified: names[:7]}}}
	decision, err := policy.Select(names, report)
	if err != nil || decision.Summary.Stage != StageBasic || !slices.Equal(decision.Members, names[:3]) || decision.Summary.QualifiedCount != 9 {
		t.Fatalf("limit was applied before the floor or report order overrode policy: %+v, %v", decision, err)
	}
	report.Stages[1].Qualified = names[:8]
	decision, err = policy.Select(names, report)
	if err != nil || decision.Summary.Stage != StageEnhanced {
		t.Fatalf("enhanced recovery failed: %+v, %v", decision, err)
	}
	policy.Minimum = 9
	report.Stages[0].Qualified = names[:8]
	decision, err = policy.Select(names, report)
	if err != nil || decision.Summary.Stage != StageAll || !slices.Equal(decision.Members, names) {
		t.Fatalf("changing policy data did not change the decision: %+v, %v", decision, err)
	}
}

func TestSelectionRejectsInvalidProbeEvidence(t *testing.T) {
	policy := SelectionPolicy{Stages: []string{StageSMTP}, Minimum: 8, OnInsufficient: UseAll}
	for _, report := range []ProbeReport{
		{},
		{Stages: []ProbeStage{{ID: StageSMTP, Qualified: []string{"invented"}}}},
		{Stages: []ProbeStage{{ID: StageSMTP, Qualified: []string{"a", "a"}}}},
		{Stages: []ProbeStage{{ID: StageSMTP}, {ID: StageSMTP}}},
	} {
		if _, err := policy.Select([]string{"a"}, report); err == nil {
			t.Fatalf("invalid measurement evidence was hidden by all-exit fallback: %+v", report)
		}
	}
}

func TestPrefilterErrorsNeverBecomeFallbackDecisions(t *testing.T) {
	failure := errors.New("isolated core failed")
	for _, cause := range []error{failure, context.Canceled} {
		definition := PoolDefinition{Policy: SelectionPolicy{Stages: []string{StageBasic}, Minimum: 8, OnInsufficient: UseAll},
			Prefilter: prefilterFunc(func(context.Context, ProbeRequest) (ProbeReport, error) { return ProbeReport{}, cause })}
		result, err := runPrefilter(t.Context(), ProbeRequest{Names: []string{"a"}}, definition)
		if !errors.Is(err, cause) || result.Selection != nil || len(result.Qualified) != 0 {
			t.Fatalf("probe failure became an admission decision: %+v, %v", result, err)
		}
	}
}

func TestChatGPTEmptyActionsRemainExplicit(t *testing.T) {
	for _, id := range []string{poolcontract.ChatGPTCapability, poolcontract.ChatGPTUSCapability, poolcontract.ChatGPTTWCapability} {
		for _, enhanced := range []bool{false, true} {
			definition, err := definitionFor(id, Options{EnhancedFilter: enhanced})
			if err != nil {
				t.Fatal(err)
			}
			definition.Prefilter = prefilterFunc(func(context.Context, ProbeRequest) (ProbeReport, error) {
				return ProbeReport{Stages: []ProbeStage{{ID: StageChatGPT, Measurements: capability.Result{Profile: id}}}}, nil
			})
			result, err := runPrefilter(t.Context(), ProbeRequest{Names: []string{"a"}}, definition)
			if err != nil || result.ShouldPublish() == enhanced || result.DiscardedEmpty != enhanced || len(result.Qualified) != 0 || result.Selection.Stage == StageAll {
				t.Fatalf("ChatGPT policy changed: %+v / %+v, %v", result, result.Selection, err)
			}
		}
	}
}

func TestEveryRegisteredPoolHasPrefilter(t *testing.T) {
	for _, pool := range poolcontract.All() {
		if definition, err := definitionFor(pool.Capability, Options{}); err != nil || definition.Prefilter == nil {
			t.Fatalf("pool %q has no prefilter: %v", pool.Capability, err)
		}
	}
}

func TestEveryRegisteredPoolCapsQualifiedMembershipAtFifty(t *testing.T) {
	names := make([]string, 75)
	for i := range names {
		names[i] = fmt.Sprintf("exit-%03d", i)
	}
	for _, pool := range poolcontract.All() {
		t.Run(pool.Capability, func(t *testing.T) {
			definition, err := definitionFor(pool.Capability, Options{})
			if err != nil {
				t.Fatal(err)
			}
			stage := definition.Policy.Stages[len(definition.Policy.Stages)-1]
			definition.Prefilter = prefilterFunc(func(context.Context, ProbeRequest) (ProbeReport, error) {
				return ProbeReport{Stages: []ProbeStage{{ID: stage, Qualified: names}}}, nil
			})
			result, err := runPrefilter(t.Context(), ProbeRequest{Names: names}, definition)
			if err != nil || !slices.Equal(result.Qualified, names[:50]) || result.Selection.QualifiedCount != 75 {
				t.Fatalf("qualified membership was not capped or measured qualifiers were lost: %+v, %v", result, err)
			}
		})
	}
}
