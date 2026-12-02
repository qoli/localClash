package poolprepare

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"localclash/internal/capability"
	"localclash/internal/poolcontract"
)

// autoProbeEvidence records qualification, independently of the calling CLI.
// Publication and live routing require their own provider/runtime evidence.
type autoProbeEvidence struct {
	Version       int               `json:"version"`
	Phase         string            `json:"phase"`
	InputRevision string            `json:"input_revision"`
	CompletedAt   time.Time         `json:"completed_at"`
	Result        capability.Result `json:"result"`
}

func autoProbeEvidencePath(runtimeDir string) string {
	return filepath.Join(runtimeDir, poolcontract.Directory, "auto-last-probe.json")
}

func writeAutoProbeEvidence(runtimeDir, revision string, result capability.Result) error {
	return writeProbeEvidence(autoProbeEvidencePath(runtimeDir), revision, result)
}

func bulkProbeEvidencePath(runtimeDir string) string {
	return filepath.Join(runtimeDir, poolcontract.Directory, "youtube-last-probe.json")
}

func writeProbeEvidence(path, revision string, result capability.Result) error {
	phase := result.Phase
	if phase == "" {
		phase = capability.PhaseQualification
	}
	data, err := json.Marshal(autoProbeEvidence{Version: 1, Phase: phase, InputRevision: revision,
		CompletedAt: time.Now().UTC(), Result: result})
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	return poolcontract.WriteFile(path, data)
}
