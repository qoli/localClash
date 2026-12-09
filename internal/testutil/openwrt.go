package testutil

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const LANStatus = `{"up":true,"ipv4-address":[{"address":"192.168.101.1","mask":24}]}`

// OpenWrtLAN supplies the read-only netifd boundary for host-side tests.
// It is not a substitute for DNS acceptance on an actual OpenWrt runtime.
func OpenWrtLAN(t testing.TB, status string) {
	t.Helper()
	dir := t.TempDir()
	script := "#!/bin/sh\n[ \"$*\" = 'call network.interface.lan status' ] || exit 91\nprintf '%s\\n' '" + strings.ReplaceAll(status, "'", "'\"'\"'") + "'\n"
	if err := os.WriteFile(filepath.Join(dir, "ubus"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}
