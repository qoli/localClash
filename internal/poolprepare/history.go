package poolprepare

import (
	"encoding/json"
	"errors"
	"fmt"
	"localclash/internal/poolcontract"
	"os"
	"path/filepath"
)

func historyPath(runtime, id string) string {
	return filepath.Join(runtime, poolcontract.Directory, "communication-tests", id+".history.json")
}
func readHistory(path string) (HistorySnapshot, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return HistorySnapshot{}, nil
	}
	if err != nil {
		return HistorySnapshot{}, err
	}
	var history HistorySnapshot
	if err := json.Unmarshal(data, &history); err != nil {
		return history, fmt.Errorf("read communication test history: %w", err)
	}
	if history.ProtocolVersion != ProtocolVersion {
		return history, fmt.Errorf("unsupported communication history protocol %d", history.ProtocolVersion)
	}
	return history, nil
}
func writeRun(runtime string, run RunResult) error {
	path := historyPath(runtime, run.TestID)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := json.Marshal(run.History)
	if err != nil {
		return err
	}
	if err := poolcontract.WriteFile(path, data); err != nil {
		return err
	}
	data, err = json.Marshal(run)
	if err != nil {
		return err
	}
	return poolcontract.WriteFile(filepath.Join(filepath.Dir(path), run.TestID+".run.json"), data)
}
