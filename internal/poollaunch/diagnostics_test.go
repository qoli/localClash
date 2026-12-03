package poollaunch

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"localclash/internal/capability"
)

func TestWorkerDiagnosticsStreamsOnlyMediaTimingsBeforeCompletion(t *testing.T) {
	var streamed bytes.Buffer
	diagnostics := workerDiagnostics{timings: &streamed}
	line := `{"event":"youtube_probe_timing","candidate":"test-exit","step":{"stage":"player","duration_ms":20,"outcome":"error","error":"timeout"},"private_url":"https://media.invalid/private-token"}` + "\n"
	if _, err := diagnostics.Write([]byte(line[:37])); err != nil || streamed.Len() != 0 {
		t.Fatalf("partial record was emitted: %v", err)
	}
	if _, err := diagnostics.Write([]byte(line[37:] + "worker failure\ntrailing diagnostic")); err != nil {
		t.Fatal(err)
	}
	// No flush or process completion has occurred at this point.
	var timing capability.YouTubeProbeTiming
	if err := json.Unmarshal(streamed.Bytes(), &timing); err != nil || timing.Step.Stage != "player" || timing.Step.Error != "timeout" {
		t.Fatalf("timing was buffered until worker completion: %s, %v", streamed.String(), err)
	}
	if strings.Contains(streamed.String(), "private") || strings.Contains(streamed.String(), "worker failure") {
		t.Fatal("ordinary diagnostics or unregistered fields were streamed")
	}
	diagnostics.flush()
	if diagnostics.stderr.String() != "worker failure\ntrailing diagnostic" || strings.Contains(diagnostics.stderr.String(), capability.YouTubeProbeTimingEvent) {
		t.Fatalf("worker error/debug handling changed or timing would be duplicated: %s", diagnostics.stderr.String())
	}
}
