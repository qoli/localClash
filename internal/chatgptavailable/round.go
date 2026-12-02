package chatgptavailable

import "context"

// ProbeRound shares completed observations between strategy pools in one
// refresh with identical subscription, core and probe options. It is never
// persisted or reused for another refresh. The gate also avoids duplicate
// in-flight tests when initial preparation starts both strategies concurrently.
type ProbeRound struct {
	gate         chan struct{}
	observations map[string]Observation
}

func NewProbeRound() *ProbeRound {
	return &ProbeRound{gate: make(chan struct{}, 1), observations: make(map[string]Observation)}
}

func (round *ProbeRound) acquire(ctx context.Context) error {
	select {
	case round.gate <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (round *ProbeRound) release() { <-round.gate }
