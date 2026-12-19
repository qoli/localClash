//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd

package smartobserve

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"syscall"
)

// Use a short, private, per-workspace path even if the observations symlink
// is dangling or mounted read-only. Only the collector creates the directory.
func LiveSocket(dir string, create bool) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(abs))
	root := fmt.Sprintf("/tmp/localclash-%d-%x", os.Geteuid(), sum[:16])
	if create {
		if err := os.Mkdir(root, 0700); err != nil && !os.IsExist(err) {
			return "", err
		}
	}
	fi, err := os.Lstat(root)
	if err != nil {
		return "", err
	}
	if !fi.IsDir() || fi.Mode().Perm() != 0700 || fi.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
		return "", errors.New("unsafe collector socket directory")
	}
	return filepath.Join(root, "live.sock"), nil
}

func ListenLive(dir string) (net.Listener, func(), error) {
	path, err := LiveSocket(dir, true)
	if err != nil {
		return nil, nil, err
	}
	f, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, nil, err
	}
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, nil, fmt.Errorf("collector already running: %w", err)
	}
	if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSocket != 0 {
		os.Remove(path)
	}
	l, err := net.Listen("unix", path)
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	closeAll := func() { l.Close(); f.Close() }
	if err = os.Chmod(path, 0600); err != nil {
		closeAll()
		return nil, nil, err
	}
	return l, closeAll, nil
}
