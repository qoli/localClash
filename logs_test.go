package main

import (
	"strings"
	"testing"
)

func TestLogObservationFlagsDoNotBootstrapRuntime(t *testing.T) {
	for _, args := range [][]string{
		{"logs", "observations", "--since", "2026-12-05T00:00:00+08:00", "--until", "2026-12-05T00:00:00+08:00"},
		{"logs", "observations", "--since", "2026-12-05T01:00:00+08:00", "--until", "2026-12-05T00:00:00+08:00"},
	} {
		if err := run(args); err == nil || !strings.Contains(err.Error(), "until must be after since") {
			t.Fatalf("args=%v err=%v", args, err)
		}
	}
	if err := run([]string{"logs", "collect", "--observe-interval", "0"}); err == nil || !strings.Contains(err.Error(), "interval") {
		t.Fatalf("invalid interval=%v", err)
	}
	for _, value := range []string{"0", "-1h"} {
		if err := run([]string{"logs", "observations", "--reward-half-life", value}); err == nil || !strings.Contains(err.Error(), "reward half-life must be positive") {
			t.Fatalf("invalid half-life %s=%v", value, err)
		}
	}
}

func TestExternalRewardCLIRejectsApplicationBeforeStartingCollection(t *testing.T) {
	for _, args := range [][]string{
		{"logs", "collect", "--external-rewards", "apply"},
		{"logs", "collect", "--external-rewards", "unknown"},
	} {
		if err := run(args); err == nil || !strings.Contains(err.Error(), "only observe or off") {
			t.Fatalf("unsafe mode %v: %v", args, err)
		}
	}
}
