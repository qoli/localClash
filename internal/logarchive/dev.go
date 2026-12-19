package logarchive

import (
	"errors"
	"os"
	"time"
)

// DevArchive never calls into scoring or waits for a scoring cursor.
type DevArchive struct {
	a      *archive
	unlock func()
}

func OpenDev(dir string, now time.Time, budget int64) (*DevArchive, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || info.Mode().Perm() != 0700 {
		return nil, errors.New("developer archive must be a private directory")
	}
	unlock, err := lockArchive(dir)
	if err != nil {
		return nil, err
	}
	// Preserve existing evidence on migration. A legacy overage is reported
	// rather than evicting unexpired data on startup.
	a, err := openRetainingPolicyArchive(dir, now, nil, budget, Window, true)
	if err != nil {
		unlock()
		return nil, err
	}
	return &DevArchive{a, unlock}, nil
}

func (d *DevArchive) Append(records []Record) error {
	for i := range records {
		records[i].Message = redact(records[i].Message)
	}
	return d.a.appendBatch(records)
}
func (d *DevArchive) Prune(now time.Time) error { return d.a.prune(now) }
func (d *DevArchive) Close() error              { defer d.unlock(); return d.a.close() }
