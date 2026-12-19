package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	"localclash/internal/poolcontract"
	"localclash/internal/poolprepare"
	"localclash/internal/runtimesupervision"
)

type cfMark struct {
	Blocked   bool      `json:"blocked"`
	CheckedAt time.Time `json:"checked_at"`
}

type cfHistory struct {
	TestID    string            `json:"test_id"`
	UpdatedAt time.Time         `json:"updated_at"`
	Checked   int               `json:"checked"`
	Retried   int               `json:"retried"`
	Blocked   int               `json:"blocked"`
	Marks     map[string]cfMark `json:"marks"`
}

func cfPath(dir string) string {
	return filepath.Join(dir, poolcontract.Directory, "automatic-cf.json")
}

func readCFHistory(dir string) (cfHistory, error) {
	var h cfHistory
	data, err := os.ReadFile(cfPath(dir))
	if errors.Is(err, os.ErrNotExist) {
		return h, nil
	}
	if err != nil {
		return h, err
	}
	if err := json.Unmarshal(data, &h); err != nil {
		return h, err
	}
	if h.Marks == nil {
		return h, errors.New("missing automatic CF marks")
	}
	// Legacy snapshots describe script downloads, not API access.
	if h.TestID == "" {
		return cfHistory{}, nil
	}
	if h.TestID != poolprepare.AutomaticCFID {
		return cfHistory{}, errors.New("unknown automatic CF test")
	}
	return h, nil
}

func (h cfHistory) blocked() map[string]bool {
	denied := make(map[string]bool)
	for id, m := range h.Marks {
		if m.Blocked {
			denied[id] = true
		}
	}
	return denied
}

func testAutomaticCF(ctx context.Context, dir string, budget poolprepare.Budget) error {
	_, err := automaticRound(ctx, dir, &budget)
	if errors.Is(err, poolprepare.ErrNoHealthHistory) {
		return nil
	}
	return err
}

func refreshCF(ctx context.Context, live *activeRuntime, input poolcontract.Input, selection poolprepare.AutomaticSelection, h cfHistory, budget poolprepare.Budget) error {
	if len(selection.Probes) == 0 {
		return nil
	}
	records := make(map[string]poolprepare.HistoryRecord)
	for id, mark := range h.Marks {
		verdict := poolprepare.Passed
		if mark.Blocked {
			verdict = poolprepare.Failed
		}
		records[id] = poolprepare.HistoryRecord{Verdict: verdict, CheckedAt: mark.CheckedAt}
	}
	result, err := poolprepare.RunAutomaticCF(ctx, selection.Probes, records, budget, poolprepare.MihomoTransportFactory{
		CorePath: live.state.LauncherPath, RuntimeParent: live.workDir, Definitions: input.Proxies,
	})
	if err != nil {
		return err
	}
	completed := make(map[string]cfMark)
	retries := 0
	for _, r := range result.Results {
		if r.Verdict == poolprepare.Cancelled {
			continue
		}
		if r.Attributes["retried"] == "true" {
			retries++
		}
		completed[r.ID] = cfMark{Blocked: r.Verdict != poolprepare.Passed, CheckedAt: r.CheckedAt}
	}
	if len(completed) == 0 {
		return nil
	}
	return runtimesupervision.WithLock(live.workDir, func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		current, config, err := readActiveRuntime(live.workDir)
		if err != nil {
			return err
		}
		defer current.client.HTTPClient.CloseIdleConnections()
		if err := verifyPoolInputs(live.state, current.state, config, poolcontract.Automatic(), input.Revision); err != nil {
			return err
		}
		previous, err := readCFHistory(live.workDir)
		if err != nil {
			return err
		}
		next := previous.merge(selection.Inventory, completed, retries)
		return writePoolJSON(cfPath(live.workDir), next)
	})
}

// Inactive or budget-skipped exits keep their last verdict until a successful
// retest. Forget IDs no longer present in the subscription.
func (h cfHistory) merge(inventory map[string]bool, completed map[string]cfMark, retries int) cfHistory {
	next := cfHistory{TestID: poolprepare.AutomaticCFID, UpdatedAt: time.Now().UTC(), Checked: len(completed), Retried: retries, Marks: make(map[string]cfMark)}
	for id := range inventory {
		mark, ok := h.Marks[id]
		if fresh, done := completed[id]; done && (!ok || fresh.CheckedAt.After(mark.CheckedAt)) {
			mark, ok = fresh, true
		}
		if ok {
			next.Marks[id] = mark
			if mark.Blocked {
				next.Blocked++
			}
		}
	}
	return next
}
