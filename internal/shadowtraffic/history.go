package shadowtraffic

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Only explicit, non-secret fields go to disk. In particular a job's
// subscription definition and raw controller frames never enter history.
type Entry struct {
	At          time.Time    `json:"at"`
	Event       string       `json:"event"`
	Host        string       `json:"host,omitempty"`
	Profile     string       `json:"profile,omitempty"`
	Endpoint    string       `json:"endpoint_id,omitempty"`
	Attempt     int          `json:"attempt,omitempty"`
	Comparison  *Comparison  `json:"comparison,omitempty"`
	Trial       *Trial       `json:"trial,omitempty"`
	Exploration *Exploration `json:"exploration,omitempty"`
	Coverage    *Coverage    `json:"score_coverage,omitempty"`
	Scheduling  *Scheduling  `json:"scheduling,omitempty"`
	Result      *Result      `json:"result,omitempty"`
	Ranking     *Ranking     `json:"ranking,omitempty"`
}

// One append per event, separate from the bounded, replaceable live snapshot.
// A reservation without a result denotes an interrupted measurement.
func appendHistory(dir string, e Entry) error {
	if e.At.IsZero() {
		e.At = time.Now().UTC()
	}
	dir = filepath.Join(dir, "history")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	name := e.At.UTC().Format(time.DateOnly) + ".jsonl"
	b, err := json.Marshal(e)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(append(b, '\n'))
	return errors.Join(err, f.Sync(), f.Close())
}

func prune(dir string, now time.Time) error {
	dir = filepath.Join(dir, "history")
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, e := range entries {
		if !e.Type().IsRegular() || !strings.HasSuffix(e.Name(), ".jsonl") {
			continue
		}
		day, err := time.Parse(time.DateOnly, strings.TrimSuffix(e.Name(), ".jsonl"))
		if err == nil && now.Sub(day) >= retention+24*time.Hour {
			if err := os.Remove(filepath.Join(dir, e.Name())); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	return nil
}

func StreamEvent(dir, kind string) error {
	return appendHistory(dir, Entry{Event: kind})
}
