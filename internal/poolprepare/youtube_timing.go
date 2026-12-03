package poolprepare

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/url"
	"time"

	"localclash/internal/capability"
)

type bulkMediaTraceKey struct{}

type bulkMediaTrace struct {
	candidate string
	steps     []capability.MediaProbeStep
	output    io.Writer
}

// bulkMediaFailure is a fixed reason code, not an upstream error message.
type bulkMediaFailure string

func (err bulkMediaFailure) Error() string { return string(err) }

func recordBulkMediaStep(ctx context.Context, started time.Time, step capability.MediaProbeStep, err error) {
	trace, _ := ctx.Value(bulkMediaTraceKey{}).(*bulkMediaTrace)
	if trace == nil {
		return
	}
	if step.Outcome != "skipped" {
		step.DurationMS = time.Since(started).Milliseconds()
		step.Outcome = "ok"
		if err != nil {
			step.Outcome, step.Error = "error", bulkMediaError(err)
		}
	}
	trace.steps = append(trace.steps, step)
	if trace.output != nil {
		_ = json.NewEncoder(trace.output).Encode(capability.YouTubeProbeTiming{
			Event: capability.YouTubeProbeTimingEvent, At: time.Now().UTC(),
			Candidate: trace.candidate, Step: step,
		})
	}
}

func bulkMediaError(err error) string {
	var networkError net.Error
	var requestError *url.Error
	var failure bulkMediaFailure
	var syntaxError *json.SyntaxError
	switch {
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &networkError) && networkError.Timeout():
		return "timeout"
	case errors.As(err, &failure):
		return string(failure)
	case errors.As(err, &requestError):
		return "transport_error"
	case errors.As(err, &syntaxError):
		return "invalid_json"
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return "incomplete_body"
	default:
		return "request_or_content_error"
	}
}
