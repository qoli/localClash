package poolprepare

import (
	"fmt"

	"localclash/internal/poolcontract"
)

// Availability-oriented pools admit all selectable exits below this floor.
const minimumQualifiedExits = 8

// Add a measurement adapter and its selection policy here, and register the
// provider/version metadata in poolcontract. Admission rules belong here rather
// than in adapters; changing them also requires a qualification-version bump.
var definitions = map[string]PoolDefinition{
	poolcontract.AutoCapability: {
		Prefilter: autoPrefilter{probe: probeAutoBatch},
		Policy: SelectionPolicy{Stages: []string{StageEnhanced, StageBasic}, Minimum: minimumQualifiedExits,
			QualifiedLimit: poolcontract.QualifiedLimit, OnInsufficient: UseAll},
	},
	poolcontract.SMTPCapability: {
		Prefilter: smtpPrefilter{probe: smtpBatch},
		Policy: SelectionPolicy{Stages: []string{StageSMTP}, Minimum: minimumQualifiedExits,
			QualifiedLimit: poolcontract.QualifiedLimit, OnInsufficient: UseAll},
	},
	poolcontract.BulkCapability: {
		Prefilter: bulkPrefilter{},
		Policy: SelectionPolicy{Stages: []string{StageYouTube}, Minimum: minimumQualifiedExits,
			QualifiedLimit: poolcontract.QualifiedLimit, OnInsufficient: UseAll},
	},
	poolcontract.ChatGPTCapability: {
		Prefilter: chatGPTPrefilter{capability: poolcontract.ChatGPTCapability},
		Policy: SelectionPolicy{Stages: []string{StageChatGPT}, Minimum: 1,
			QualifiedLimit: poolcontract.QualifiedLimit, OnInsufficient: PublishEmpty},
	},
	poolcontract.ChatGPTUSCapability: {
		Prefilter: chatGPTPrefilter{capability: poolcontract.ChatGPTUSCapability},
		Policy: SelectionPolicy{Stages: []string{StageChatGPT}, Minimum: 1,
			QualifiedLimit: poolcontract.QualifiedLimit, OnInsufficient: PublishEmpty},
	},
	poolcontract.ChatGPTTWCapability: {
		Prefilter: chatGPTPrefilter{capability: poolcontract.ChatGPTTWCapability},
		Policy: SelectionPolicy{Stages: []string{StageChatGPT}, Minimum: 1,
			QualifiedLimit: poolcontract.QualifiedLimit, OnInsufficient: PublishEmpty},
	},
}

func definitionFor(id string, opts Options) (PoolDefinition, error) {
	definition, ok := definitions[id]
	if !ok {
		return PoolDefinition{}, fmt.Errorf("unsupported pool %q", id)
	}
	if poolcontract.IsChatGPT(id) && opts.EnhancedFilter {
		definition.Policy.OnInsufficient = KeepPrevious
	}
	return definition, nil
}
