package poolprepare

import (
	"fmt"
	"slices"

	"localclash/internal/capability"
)

const (
	StageEnhanced = "enhanced"
	StageBasic    = "basic"
	StageSMTP     = "smtp"
	StageYouTube  = "youtube"
	StageChatGPT  = "chatgpt"
	StageAll      = "all"
)

type InsufficientAction string

const (
	UseAll       InsufficientAction = "all"
	PublishEmpty InsufficientAction = "empty"
	KeepPrevious InsufficientAction = "keep_previous"
)

// SelectionPolicy is data: ordered levels, a qualification floor, a filtered
// membership limit (zero means unlimited), and an explicit terminal action.
type SelectionPolicy struct {
	Stages         []string
	Minimum        int
	QualifiedLimit int
	OnInsufficient InsufficientAction
}

type Decision struct {
	Members []string
	Summary capability.SelectionDecision
	stage   int
}

// Select is pure. The full universe is independent of probe sampling,
// deduplication, degradation exclusions, and the filtered membership limit.
func (policy SelectionPolicy) Select(universe []string, report ProbeReport) (Decision, error) {
	if policy.Minimum < 1 || policy.QualifiedLimit < 0 {
		return Decision{}, fmt.Errorf("invalid qualification floor or membership limit")
	}
	switch policy.OnInsufficient {
	case UseAll, KeepPrevious, PublishEmpty:
	default:
		return Decision{}, fmt.Errorf("unsupported insufficient-pool action %q", policy.OnInsufficient)
	}
	known := make(map[string]bool, len(universe))
	for _, name := range universe {
		known[name] = true
	}
	stages := make(map[string]int, len(report.Stages))
	for index, stage := range report.Stages {
		if _, exists := stages[stage.ID]; exists {
			return Decision{}, fmt.Errorf("prefilter repeated stage %q", stage.ID)
		}
		stages[stage.ID] = index
		seen := make(map[string]bool, len(stage.Qualified))
		for _, name := range stage.Qualified {
			if !known[name] || seen[name] {
				return Decision{}, fmt.Errorf("prefilter stage %q contains an unknown or duplicate exit", stage.ID)
			}
			seen[name] = true
		}
	}
	decision := Decision{stage: -1, Summary: capability.SelectionDecision{Minimum: policy.Minimum, Action: capability.Publish}}
	selected := -1
	for _, id := range policy.Stages {
		index, exists := stages[id]
		if !exists {
			continue
		}
		stage := report.Stages[index]
		decision.stage = index
		decision.Summary.Stages = append(decision.Summary.Stages, capability.SelectionStage{ID: id, QualifiedCount: len(stage.Qualified)})
		if selected < 0 && len(stage.Qualified) >= policy.Minimum {
			selected = index
		}
	}
	if decision.stage < 0 {
		return Decision{}, fmt.Errorf("prefilter returned no configured selection stage")
	}
	if selected >= 0 {
		decision.stage = selected
		stage := report.Stages[selected]
		decision.Members = slices.Clone(stage.Qualified)
		if policy.QualifiedLimit > 0 {
			decision.Members = decision.Members[:min(len(decision.Members), policy.QualifiedLimit)]
		}
		decision.Summary.Stage = stage.ID
		decision.Summary.QualifiedCount = len(stage.Qualified)
		decision.Summary.SelectedCount = len(decision.Members)
		if decision.Summary.Stages[0].ID != stage.ID {
			decision.Summary.Reason = "higher_stage_below_minimum"
		}
		return decision, nil
	}
	stage := report.Stages[decision.stage]
	decision.Summary.Stage = stage.ID
	decision.Summary.QualifiedCount = len(stage.Qualified)
	decision.Summary.Reason = "insufficient_qualified_exits"
	switch policy.OnInsufficient {
	case UseAll:
		decision.Summary.Stage = StageAll
		decision.Members = slices.Clone(universe)
		qualified := make(map[string]bool, len(stage.Qualified))
		for _, name := range stage.Qualified {
			qualified[name] = true
		}
		for _, name := range universe {
			if !qualified[name] {
				decision.Summary.FallbackCount++
			}
		}
	case KeepPrevious:
		decision.Summary.Action = capability.KeepPrevious
	case PublishEmpty:
	}
	decision.Summary.SelectedCount = len(decision.Members)
	return decision, nil
}
