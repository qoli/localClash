package poollaunch

import (
	"bytes"
	"encoding/json"
	"io"

	"localclash/internal/capability"
)

// Keep ordinary worker diagnostics for existing error/debug handling, while
// forwarding safe media timing records as soon as each step finishes.
type workerDiagnostics struct {
	stderr  bytes.Buffer
	pending []byte
	timings io.Writer
}

func (diagnostics *workerDiagnostics) Write(data []byte) (int, error) {
	diagnostics.pending = append(diagnostics.pending, data...)
	for {
		end := bytes.IndexByte(diagnostics.pending, '\n')
		if end < 0 {
			break
		}
		diagnostics.line(diagnostics.pending[:end+1])
		diagnostics.pending = diagnostics.pending[end+1:]
	}
	return len(data), nil
}

func (diagnostics *workerDiagnostics) flush() {
	if len(diagnostics.pending) > 0 {
		diagnostics.line(diagnostics.pending)
		diagnostics.pending = nil
	}
}

func (diagnostics *workerDiagnostics) line(line []byte) {
	var timing capability.YouTubeProbeTiming
	if json.Unmarshal(line, &timing) == nil && timing.Event == capability.YouTubeProbeTimingEvent {
		if diagnostics.timings != nil {
			_ = json.NewEncoder(diagnostics.timings).Encode(timing)
		}
		return
	}
	_, _ = diagnostics.stderr.Write(line)
}
