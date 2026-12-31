package mihomotest

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSmartFallbackProbe(t *testing.T) {
	for _, tc := range []struct {
		name, script string
		supported    bool
	}{
		{"parses policy", "if grep -q invalid-probe-event \"$4\"; then echo 'invalid fallback-on'; exit 1; fi", true},
		{"ignores policy", "exit 0", false},
		{"rejects valid policy", "echo 'invalid fallback-on'; exit 1", false},
		{"unrelated failure", "if grep -q invalid-probe-event \"$4\"; then echo 'read error'; exit 1; fi", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "core")
			script := `#!/bin/sh
[ "$1" = -d ] && [ "$2" = "$PWD" ] && [ "$3" = -f ] && [ "$5" = -t ] || exit 2
grep -q 'fallback-group: reserve' "$4" || exit 3
` + tc.script + "\n"
			if err := os.WriteFile(path, []byte(script), 0755); err != nil {
				t.Fatal(err)
			}
			if err := CheckSmartFallback(t.Context(), path); (err == nil) != tc.supported {
				t.Fatalf("supported=%v err=%v", tc.supported, err)
			}
		})
	}
}
