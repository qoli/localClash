package proxyprobe

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
)

func TestRunUntilQualifiedCountsSuccessesRatherThanAttempts(t *testing.T) {
	for _, test := range []struct {
		count, needed, wantProbed int
	}{
		{1000, 50, 75},
		{60, 50, 60},
		{60, 0, 60},
	} {
		t.Run(fmt.Sprintf("count=%d/target=%d", test.count, test.needed), func(t *testing.T) {
			var calls atomic.Int32
			batch := RunUntilQualified(t.Context(), test.count, 1, test.needed, func(_ context.Context, index int) bool {
				calls.Add(1)
				return index%3 != 0
			})
			filled := test.needed > 0 && test.wantProbed < test.count
			if len(batch.Completed) != test.wantProbed || int(calls.Load()) != test.wantProbed || batch.FilledAt.IsZero() == filled {
				t.Fatalf("batch=%+v calls=%d, want %d attempts, filled=%t", batch, calls.Load(), test.wantProbed, filled)
			}
		})
	}
}

func TestRunUntilQualifiedCancellationDrainsWithoutDispatchingMore(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	started := make(chan struct{}, 2)
	done := make(chan QualifiedBatch, 1)
	go func() {
		done <- RunUntilQualified(ctx, 1000, 2, 50, func(ctx context.Context, _ int) bool {
			started <- struct{}{}
			<-ctx.Done()
			return false
		})
	}()
	<-started
	<-started
	cancel()
	batch := <-done
	if len(batch.Completed) != 2 || !batch.FilledAt.IsZero() {
		t.Fatalf("cancellation dispatched new probes or filled the pool: %+v", batch)
	}
}
