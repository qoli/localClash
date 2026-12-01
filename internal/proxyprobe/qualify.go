package proxyprobe

import (
	"context"
	"time"
)

type QualifiedBatch struct {
	Completed    []int
	FilledAt     time.Time
	DrainedCount int
}

// RunUntilQualified stops dispatching when needed probes have passed, then
// drains checks already in flight. A nonpositive target checks every candidate.
// The caller owns per-index observations and reports cancellation or session errors.
func RunUntilQualified(ctx context.Context, count, concurrency, needed int, probe func(context.Context, int) bool) QualifiedBatch {
	if needed <= 0 {
		needed = count
	}
	type completion struct {
		index     int
		qualified bool
	}
	completed := make(chan completion)
	var batch QualifiedBatch
	next, inFlight, qualified := 0, 0, 0
	dispatch := func() {
		index := next
		next++
		inFlight++
		go func() {
			completed <- completion{index: index, qualified: probe(ctx, index)}
		}()
	}
	for next < min(concurrency, count) && ctx.Err() == nil {
		dispatch()
	}
	for inFlight > 0 {
		attempt := <-completed
		inFlight--
		batch.Completed = append(batch.Completed, attempt.index)
		if attempt.qualified {
			qualified++
			if qualified == needed {
				batch.FilledAt = time.Now()
				batch.DrainedCount = inFlight
			}
		}
		if qualified < needed && next < count && ctx.Err() == nil {
			dispatch()
		}
	}
	return batch
}
