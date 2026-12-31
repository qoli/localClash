package mihomotest

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// CheckSmartFallback distinguishes cores that parse the fallback policy from
// older cores that silently accept unknown YAML keys. Never use live state.
func CheckSmartFallback(ctx context.Context, core string) error {
	const config = `proxy-groups:
  - {name: reserve, type: smart, proxies: [REJECT]}
  - name: primary
    type: smart
    proxies: [DIRECT]
    fallback-group: reserve
    fallback-on: [no-eligible-candidate, dial-failed]
`
	path, err := filepath.Abs(core)
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "localclash-smart-probe-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	run := func(name, data string) ([]byte, error) {
		file := filepath.Join(dir, name+".yaml")
		if err := os.WriteFile(file, []byte(data), 0600); err != nil {
			return nil, err
		}
		cmd := exec.CommandContext(ctx, path, "-d", dir, "-f", file, "-t")
		cmd.Dir = dir
		return cmd.CombinedOutput()
	}
	if out, err := run("valid", config); err != nil {
		return fmt.Errorf("Smart fallback-group probe failed: %w: %s", err, out)
	}
	out, err := run("invalid", strings.Replace(config, "dial-failed", "invalid-probe-event", 1))
	if ctx.Err() != nil {
		return ctx.Err()
	}
	exit, ok := err.(*exec.ExitError)
	if !ok || exit.ExitCode() <= 0 || !bytes.Contains(out, []byte("fallback-on")) {
		return fmt.Errorf("Smart fallback-group support not confirmed: expected rejection of invalid fallback-on event (result: %v)", err)
	}
	return nil
}
