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
}
