package poolprepare

import (
	"context"
	"errors"
	"fmt"
	"time"

	"localclash/internal/capability"
	"localclash/internal/poolcontract"
	"localclash/internal/proxyprobe"
)

// Prefilter measures qualification. Selection and publication are owned by the
// common runner, so a filter never needs to implement a fallback itself.
type Prefilter interface {
	Probe(context.Context, ProbeRequest) (ProbeReport, error)
}

type ProbeRequest struct {
	Input   poolcontract.Input
	Names   []string // Complete selectable universe, before probe deduplication.
	Options Options
	Policy  SelectionPolicy
}

// ProbeStage contains ordered qualified names and their measurement evidence.
// Measurements does not describe the final admitted pool.
type ProbeStage struct {
	ID           string
	Qualified    []string
	Measurements capability.Result
}

type ProbeReport struct {
	Stages []ProbeStage
}

type PoolDefinition struct {
	Prefilter Prefilter
	Policy    SelectionPolicy
}

// Qualify measures and selects one pool; provider I/O remains in Prepare/publish.
func Qualify(ctx context.Context, pool poolcontract.Pool, input poolcontract.Input, opts Options) (capability.Result, error) {
	if opts.Concurrency < 0 {
		return capability.Result{}, errors.New("probe concurrency must be positive")
	}
	names, err := proxyprobe.SelectableNames(input.Proxies)
	if err != nil {
		return capability.Result{}, err
	}
	if opts.Concurrency == 0 {
		opts.Concurrency = DefaultConcurrency
	}
	if pool.Capability == poolcontract.BulkCapability && !opts.EnhancedFilter {
		if err := ctx.Err(); err != nil {
			return capability.Result{}, err
		}
		result := poolcontract.BulkSeed(names)
		if opts.RuntimeDir != "" {
			if err := writeProbeEvidence(bulkProbeEvidencePath(opts.RuntimeDir), input.Revision, result); err != nil {
				return capability.Result{}, fmt.Errorf("record YouTube pool bootstrap: %w", err)
			}
		}
		return result, nil
	}
	definition, err := definitionFor(pool.Capability, opts)
	if err != nil {
		return capability.Result{}, err
	}
	return runPrefilter(ctx, ProbeRequest{Input: input, Names: names, Options: opts}, definition)
}

func runPrefilter(ctx context.Context, request ProbeRequest, definition PoolDefinition) (capability.Result, error) {
	started := time.Now()
	if err := ctx.Err(); err != nil {
		return capability.Result{}, err
	}
	request.Policy = definition.Policy
	report, err := definition.Prefilter.Probe(ctx, request)
	if err != nil {
		return capability.Result{}, err
	}
	if err := ctx.Err(); err != nil {
		return capability.Result{}, err
	}
	decision, err := definition.Policy.Select(request.Names, report)
	if err != nil {
		return capability.Result{}, err
	}
	result := report.Stages[decision.stage].Measurements
	if result.Profile == poolcontract.BulkCapability {
		result.Phase = capability.PhaseQualification
	}
	result.Qualified = decision.Members
	result.QualifiedCount = len(decision.Members)
	result.RetainedCount += decision.Summary.FallbackCount
	result.Selection = &decision.Summary
	result.DiscardedEmpty = decision.Summary.Action == capability.KeepPrevious
	if result.DiscardedEmpty {
		result.SnapshotPath = ""
	}
	applyLegacySelection(&result, report)
	result.DurationMS = time.Since(started).Milliseconds()
	if result.Profile == poolcontract.AutoCapability && request.Options.RuntimeDir != "" {
		if err := writeAutoProbeEvidence(request.Options.RuntimeDir, request.Input.Revision, result); err != nil {
			return capability.Result{}, fmt.Errorf("record automatic pool qualification: %w", err)
		}
	}
	if result.Profile == poolcontract.BulkCapability && request.Options.RuntimeDir != "" {
		if err := writeProbeEvidence(bulkProbeEvidencePath(request.Options.RuntimeDir), request.Input.Revision, result); err != nil {
			return capability.Result{}, fmt.Errorf("record YouTube pool qualification: %w", err)
		}
	}
	return result, nil
}

// Preserve existing JSON diagnostics while all new pools share Selection.
func applyLegacySelection(result *capability.Result, report ProbeReport) {
	all := result.Selection.Stage == StageAll
	if quality := result.AutoQuality; quality != nil {
		quality.UsedAllFallback = all
		quality.UsedBasicFallback = len(report.Stages) > 1 && result.Selection.Stage != StageEnhanced
	}
	if quality := result.SMTPQuality; quality != nil {
		quality.UsedAllFallback = all
	}
	if quality := result.BulkQuality; quality != nil {
		quality.UsedAllFallback = all
		quality.Reserves = result.Selection.FallbackCount
		if all {
			if result.BulkTiers == nil {
				result.BulkTiers = make(map[string]string)
			}
			for _, name := range result.Qualified {
				if result.BulkTiers[name] == "" {
					result.BulkTiers[name] = "reserve"
				}
			}
		}
	}
}
