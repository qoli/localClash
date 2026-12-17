package poolprepare

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"

	"localclash/internal/capability"
	"localclash/internal/poolcontract"
	"localclash/internal/proxyprobe"
)

// Qualify is the product adapter around the common communication-test protocol.
func Qualify(ctx context.Context, pool poolcontract.Pool, input poolcontract.Input, opts Options) (capability.Result, error) {
	test, err := definitionFor(pool.Capability, opts)
	if err != nil {
		return capability.Result{}, err
	}
	source, err := NewCandidateSource(input, test.Definition().Source, opts.Reader)
	if err != nil {
		return capability.Result{}, err
	}
	previous, err := readHistory(historyPath(opts.RuntimeDir, pool.Capability))
	if err != nil {
		return capability.Result{}, err
	}
	factory := opts.Transport
	if factory == nil {
		factory = MihomoTransportFactory{CorePath: opts.CorePath, RuntimeParent: opts.ProbeDir, Definitions: input.Proxies}
	}
	run, runErr := Run(ctx, test, source, factory, previous, opts.Concurrency, opts.ProbeSlots)
	if run.ProtocolVersion == 0 {
		return capability.Result{}, runErr
	}
	run.History.InputRevision = input.Revision
	// Persist hints only for current exit identities; removed subscriptions cannot
	// accumulate history or be reintroduced by the next round.
	for id := range run.History.Records {
		if _, exists := source.byID[id]; !exists {
			delete(run.History.Records, id)
		}
	}
	saveErr := writeRun(opts.RuntimeDir, run)
	names, err := proxyprobe.SelectableNames(input.Proxies)
	if err != nil {
		return capability.Result{}, err
	}
	qualified := make(map[string]bool)
	countries := make(map[string]string)
	for _, candidate := range run.Qualified {
		record := run.History.Records[candidate.ID]
		for _, name := range candidate.Names {
			qualified[name] = true
			countries[name] = record.Attributes["country"]
		}
	}
	result := capability.Result{Profile: pool.Capability, Candidates: len(source.candidates), Probed: run.Usage.Started,
		PrioritizedCount: run.HistoryTested, UnprobedCount: len(source.candidates) - run.Usage.Started, CanceledCount: run.Usage.Cancelled,
		DeduplicatedCount: len(names) - len(source.candidates), HelperExcludedCount: len(input.Proxies) - len(names),
		Qualified: []string{}, StatsigCountries: countries, ObservedQualifiedCount: run.Delivery.Qualified, DurationMS: run.Usage.Elapsed.Milliseconds(),
		UnavailableCount: run.Usage.Completed - run.Delivery.Qualified,
		Selection: &capability.SelectionDecision{Stage: "communication_test", Minimum: run.Delivery.Minimum,
			QualifiedCount: run.Delivery.Qualified, Action: capability.Publish}}
	for _, name := range names {
		if qualified[name] {
			result.Qualified = append(result.Qualified, name)
		}
	}
	result.QualifiedCount = len(result.Qualified)
	result.Selection.SelectedCount = result.QualifiedCount
	if !run.Delivery.Sufficient {
		result.Selection.Reason = "insufficient_qualified_exits"
	}
	if !run.Delivery.Publish {
		result.Selection.Action = capability.KeepPrevious
	}
	if chat, ok := test.(*chatGPTTest); ok {
		chat.annotate(&result, run)
		if runErr == nil && saveErr == nil {
			path := filepath.Join(opts.RuntimeDir, pool.Path(input.Revision))
			if err := chat.geoFallback(&result, source, pool, path); err != nil {
				return result, fmt.Errorf("ChatGPT GeoIP fallback: %w", err)
			}
		}
	}
	if pool.Capability == poolcontract.SMTPCapability {
		result.SMTPQuality = &capability.SMTPQuality{Probed: run.Usage.Started, Passed: run.Delivery.Qualified}
	}
	summary := run
	summary.Results = nil
	data, err := json.Marshal(summary)
	if err != nil {
		return result, fmt.Errorf("encode communication test result: %w", err)
	}
	result.CommunicationTest = data
	return result, errors.Join(runErr, saveErr)
}
