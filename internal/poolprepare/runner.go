package poolprepare

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"localclash/internal/proxyprobe"
)

// Run is the only qualification scheduler. History selects candidates to test;
// successful fresh communication is the only way into the deliverable set.
func Run(ctx context.Context, test CommunicationTest, source CandidateSource, transport TransportFactory, previous HistorySnapshot, concurrency int, slots ...chan struct{}) (result RunResult, runErr error) {
	started := time.Now()
	definition := test.Definition()
	if definition.Budget.Mode == "" {
		definition.Budget.Mode = TimeBudget
	}
	if definition.Budget.Mode == TimeBudget && definition.Budget.Duration == 0 {
		definition.Budget.Duration = DefaultTestDuration
	}
	if err := validateDefinition(definition); err != nil {
		return result, err
	}
	if concurrency < 0 {
		return result, errors.New("probe concurrency must not be negative")
	}
	if concurrency == 0 {
		concurrency = DefaultConcurrency
	}
	var sharedSlots chan struct{}
	if len(slots) > 0 {
		sharedSlots = slots[0]
	}
	runCtx, cancel := context.WithCancel(ctx)
	if definition.Budget.Mode == TimeBudget {
		cancel()
		runCtx, cancel = context.WithTimeout(ctx, definition.Budget.Duration)
	}
	defer cancel()
	result = RunResult{ProtocolVersion: ProtocolVersion, TestID: definition.ID, TestVersion: definition.Version, Definition: definition,
		Usage: BudgetUsage{Mode: definition.Budget.Mode}, StopReason: "candidates_exhausted",
		History: HistorySnapshot{ProtocolVersion: ProtocolVersion, TestID: definition.ID, TestVersion: definition.Version, Records: make(map[string]HistoryRecord)}}
	if previous.ProtocolVersion == ProtocolVersion && previous.TestID == definition.ID && previous.TestVersion == definition.Version {
		maps.Copy(result.History.Records, previous.Records)
	} else {
		previous = HistorySnapshot{}
	}
	defer func() {
		result.Usage.Elapsed = time.Since(started)
		result.History.UpdatedAt = time.Now().UTC()
		if ctx.Err() != nil {
			result.StopReason = "cancelled"
			runErr = ctx.Err()
		} else if runErr != nil {
			result.StopReason = "error"
		} else if runCtx.Err() != nil {
			result.StopReason = "budget_exhausted"
		}
		result.Delivery = DeliveryDecision{Minimum: definition.Delivery.Minimum, Qualified: len(result.Qualified),
			Sufficient: len(result.Qualified) >= definition.Delivery.Minimum, Publish: runErr == nil}
		if !result.Delivery.Sufficient {
			result.Delivery.Action = definition.Delivery.OnInsufficient
			switch definition.Delivery.OnInsufficient {
			case PublishEmpty:
				result.Qualified = nil
			case FailDelivery:
				result.Delivery.Publish = false
				runErr = errors.Join(runErr, fmt.Errorf("communication test %s qualified %d exits; minimum is %d", definition.ID, result.Delivery.Qualified, definition.Delivery.Minimum))
			}
		}
		if runErr != nil {
			result.Delivery.Publish = false
		}
	}()

	var refs []ExitRef
	for id, record := range previous.Records {
		if record.Verdict == Passed {
			refs = append(refs, ExitRef{ID: id, Names: record.Names})
		}
	}
	// Stable input to Resolve even though persisted records are a map.
	slices.SortFunc(refs, func(a, b ExitRef) int {
		if a.ID < b.ID {
			return -1
		}
		if a.ID > b.ID {
			return 1
		}
		return 0
	})
	seen := make(map[string]bool)
	var seenIDs []string
	for phase := 0; phase < 2 && runCtx.Err() == nil; phase++ {
		if definition.Budget.Mode == ExitBudget && result.Usage.Started >= definition.Budget.Exits {
			result.StopReason = "budget_exhausted"
			break
		}
		if phase == 0 && len(refs) == 0 {
			continue
		}
		var snapshot CandidateSnapshot
		var err error
		if phase == 0 {
			snapshot, err = source.Resolve(runCtx, refs)
		} else {
			snapshot, err = source.Expand(runCtx, definition.Source, seenIDs)
		}
		if err != nil {
			if runCtx.Err() != nil && ctx.Err() == nil {
				break
			}
			return result, fmt.Errorf("discover communication test candidates: %w", err)
		}
		if !snapshot.Complete {
			return result, errors.New("communication test candidate source returned an incomplete snapshot")
		}
		var candidates []Candidate
		for _, candidate := range snapshot.Candidates {
			if seen[candidate.ID] {
				continue
			}
			seen[candidate.ID] = true
			seenIDs = append(seenIDs, candidate.ID)
			if record, exists := previous.Records[candidate.ID]; exists {
				record := record
				candidate.History = &record
			}
			candidates = append(candidates, candidate)
		}
		result.Sources = append(result.Sources, CandidateSnapshot{Source: snapshot.Source, FetchedAt: snapshot.FetchedAt, Complete: true})
		ordered, err := test.Order(runCtx, slices.Clone(candidates))
		if err != nil {
			if runCtx.Err() != nil && ctx.Err() == nil {
				break
			}
			return result, fmt.Errorf("order communication test candidates: %w", err)
		}
		if err := verifyOrder(candidates, ordered); err != nil {
			return result, err
		}
		for offset := 0; offset < len(ordered) && runCtx.Err() == nil; {
			count := min(proxyprobe.BatchSize, len(ordered)-offset)
			if definition.Budget.Mode == ExitBudget {
				count = min(count, definition.Budget.Exits-result.Usage.Started)
				if count <= 0 {
					result.StopReason = "budget_exhausted"
					break
				}
			}
			batch := ordered[offset : offset+count]
			session, err := transport.Open(runCtx, batch)
			if err != nil {
				if runCtx.Err() != nil && ctx.Err() == nil {
					break
				}
				return result, fmt.Errorf("open communication test transport: %w", err)
			}
			observations, err := runBatch(runCtx, test, session, batch, definition.ExitTimeout, concurrency, sharedSlots)
			err = errors.Join(err, session.Err(), session.Close())
			for index, observation := range observations {
				if observation.ID == "" {
					continue
				}
				candidate := batch[index]
				result.Usage.Started++
				result.Results = append(result.Results, observation)
				if phase == 0 {
					result.HistoryTested++
				} else {
					result.ExpandedTested++
				}
				if observation.Verdict == Cancelled {
					result.Usage.Cancelled++
					continue
				}
				result.Usage.Completed++
				result.History.Records[candidate.ID] = HistoryRecord{Names: slices.Clone(candidate.Names), Verdict: observation.Verdict,
					CheckedAt: observation.CheckedAt, Duration: observation.Duration, Attributes: observation.Attributes}
				if observation.Verdict == Passed {
					result.Qualified = append(result.Qualified, candidate)
					if phase == 0 {
						result.HistoryPassed++
					} else {
						result.ExpandedPassed++
					}
				}
			}
			if err != nil && runCtx.Err() == nil {
				return result, err
			}
			offset += count
		}
	}
	return result, nil
}

func validateDefinition(d TestDefinition) error {
	if d.ID == "" || d.Version < 1 || d.ExitTimeout <= 0 || d.Delivery.Minimum < 1 {
		return errors.New("communication test requires identity, version, exit timeout and delivery minimum")
	}
	if d.Budget.Mode != TimeBudget && d.Budget.Mode != ExitBudget {
		return errors.New("unsupported communication test budget mode")
	}
	if d.Budget.Mode == TimeBudget && (d.Budget.Duration <= 0 || d.Budget.Exits != 0) || d.Budget.Mode == ExitBudget && (d.Budget.Exits <= 0 || d.Budget.Duration != 0) {
		return errors.New("communication test budget must define either elapsed time or distinct exit count")
	}
	switch d.Delivery.OnInsufficient {
	case PublishCurrent, PublishEmpty, FailDelivery:
	default:
		return errors.New("communication test requires an explicit insufficient-delivery action")
	}
	return nil
}

func verifyOrder(before, after []Candidate) error {
	if len(before) != len(after) {
		return errors.New("communication test ordering changed the candidate set")
	}
	ids := make(map[string]bool, len(before))
	for _, c := range before {
		ids[c.ID] = true
	}
	for _, c := range after {
		if !ids[c.ID] {
			return errors.New("communication test ordering returned an unknown or duplicate exit")
		}
		delete(ids, c.ID)
	}
	return nil
}

func runBatch(ctx context.Context, test CommunicationTest, session ProbeTransport, candidates []Candidate, timeout time.Duration, concurrency int, slots chan struct{}) ([]ProbeResult, error) {
	results := make([]ProbeResult, len(candidates))
	batchCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	jobs := make(chan int)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var failure error
	for worker := 0; worker < min(concurrency, len(candidates)); worker++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for index := range jobs {
				if batchCtx.Err() != nil {
					continue
				}
				if slots != nil {
					select {
					case slots <- struct{}{}:
					case <-batchCtx.Done():
						continue
					}
				}
				started := time.Now()
				probeCtx, stop := context.WithTimeout(batchCtx, timeout)
				observation, err := test.Probe(probeCtx, candidates[index], session)
				observation.ID = candidates[index].ID
				observation.CheckedAt, observation.Duration = time.Now().UTC(), time.Since(started)
				if batchCtx.Err() != nil {
					observation.Verdict = Cancelled
				} else if probeCtx.Err() != nil {
					observation.Verdict = TimedOut
				} else if err != nil {
					mu.Lock()
					failure = errors.Join(failure, err)
					mu.Unlock()
					cancel()
					observation.Verdict = Cancelled
				} else if observation.Verdict != Passed && observation.Verdict != Failed && observation.Verdict != TimedOut {
					mu.Lock()
					failure = errors.Join(failure, errors.New("communication test returned an invalid verdict"))
					mu.Unlock()
					cancel()
					observation.Verdict = Cancelled
				}
				stop()
				if slots != nil {
					<-slots
				}
				results[index] = observation
			}
		}()
	}
dispatch:
	for index := range candidates {
		select {
		case <-batchCtx.Done():
			break dispatch
		case jobs <- index:
		}
	}
	close(jobs)
	wg.Wait()
	return results, failure
}
