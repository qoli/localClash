//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd

package logarchive

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

func lockArchive(dir string) (func(), error) {
	return lockFile(dir, "collector.lock", syscall.LOCK_EX|syscall.LOCK_NB)
}

// RetainSegments prevents retention from unlinking a reader's source files.
// Open the observation database first: retirement consumes its segment before
// acquiring the exclusive lease. Appending records does not require this lock.
func RetainSegments(dir string) (func(), error) {
	return lockFile(dir, "segments.lock", syscall.LOCK_SH)
}

func lockRetirement(dir string) (func(), error) {
	return lockFile(dir, "segments.lock", syscall.LOCK_EX)
}

func lockFile(dir, name string, operation int) (func(), error) {
	f, err := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0600)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
		f.Close()
		return nil, fmt.Errorf("%s must be a regular 0600 file", name)
	}
	if err := syscall.Flock(int(f.Fd()), operation); err != nil {
		f.Close()
		return nil, err
	}
	return func() { syscall.Flock(int(f.Fd()), syscall.LOCK_UN); f.Close() }, nil
}
