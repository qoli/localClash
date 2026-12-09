package logarchive

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

func TestStorageModeFiltersOnlyNormalDebugAndDrains(t *testing.T) {
	for _, raw := range []bool{false, true} {
		t.Run(map[bool]string{false: "normal", true: "developer"}[raw], func(t *testing.T) {
			dir := t.TempDir()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			err := runPolicyCollector(ctx, dir, nil, func(ctx context.Context, emit func(Record)) {
				for _, message := range []string{"ordinary debug", "[Required] evidence"} {
					emit(Record{ReceivedAt: time.Now().UTC(), Kind: "log", Level: "debug", Message: message})
				}
				cancel()
			}, func() (StoragePolicy, error) {
				return StoragePolicy{Budget: 1 << 20, Window: 10 * time.Minute, KeepRaw: raw}, nil
			}, func(message string) bool { return strings.HasPrefix(message, "[Required]") })
			if err != nil {
				t.Fatal(err)
			}
			var messages []string
			for _, r := range records(t, dir) {
				if r.Kind == "log" {
					messages = append(messages, r.Message)
				}
			}
			want := 1
			if raw {
				want = 2
			}
			if len(messages) != want || messages[len(messages)-1] != "[Required] evidence" {
				t.Fatalf("raw=%v messages=%v", raw, messages)
			}
			mode, err := readArchiveMode(dir)
			if err != nil || mode != raw {
				t.Fatalf("mode not durable: %v %v", mode, err)
			}
		})
	}
}

func TestDisablingRawConsumesBeforeRemovalAndSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	consumed := 0
	a, err := openObservedArchive(dir, time.Now(), func(path string) error {
		data, err := os.ReadFile(path)
		if err == nil && !strings.Contains(string(data), "raw payload") {
			t.Fatal("source changed before consumption")
		}
		consumed++
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.append(Record{ReceivedAt: time.Now(), Kind: "log", Message: "raw payload"}); err != nil {
		t.Fatal(err)
	}
	if err := writeArchiveMode(dir, true); err != nil {
		t.Fatal(err)
	}
	if err := a.close(); err != nil {
		t.Fatal(err)
	}
	// Simulate mode being turned off while the collector is stopped.
	a, err = openObservedArchive(dir, time.Now(), a.beforeRemove)
	if err != nil {
		t.Fatal(err)
	}
	defer a.close()
	previous, err := readArchiveMode(dir)
	if err != nil || !previous {
		t.Fatal("lost persisted raw mode", err)
	}
	if err := a.applyStoragePolicy(previous, StoragePolicy{Budget: 1 << 20, Window: 10 * time.Minute}); err != nil {
		t.Fatal(err)
	}
	if consumed != 1 || len(records(t, dir)) != 0 {
		t.Fatal("extra raw was retained or removed without consumption")
	}
	mode, err := readArchiveMode(dir)
	if err != nil || mode {
		t.Fatal("disabled raw mode not durable", err)
	}
}

func TestRawModeChangeFailurePreservesSource(t *testing.T) {
	dir := t.TempDir()
	a, err := openObservedArchive(dir, time.Now(), func(string) error { return errors.New("ingestion failed") })
	if err != nil {
		t.Fatal(err)
	}
	defer a.close()
	if err := a.append(Record{ReceivedAt: time.Now(), Kind: "log", Message: "raw payload"}); err != nil {
		t.Fatal(err)
	}
	err = a.applyStoragePolicy(true, StoragePolicy{Budget: 1 << 20, Window: 10 * time.Minute})
	if err == nil || !strings.Contains(err.Error(), "ingestion failed") || len(records(t, dir)) != 1 {
		t.Fatalf("failed switch lost source: %v", err)
	}
}
