package smartobserve

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

const (
	DetailWindow                 = 10 * time.Minute
	SummaryWindow                = 24 * time.Hour
	DefaultStorageBudget   int64 = 64 << 20
	DeveloperStorageBudget int64 = 15 << 30
	// Developer mode reserves up to 1 GiB for indexed observations, rather
	// than leaving them at the normal 64 MiB while only raw logs can grow.
	DeveloperObservationBudget int64 = 1 << 30
)

// StoragePolicy belongs to Core. LuCI only changes DeveloperRaw through the
// product command. Tier reservations sum to Budget, including index pages.
type StoragePolicy struct {
	expireOnly    bool
	SchemaVersion int   `json:"schema_version"`
	DeveloperRaw  bool  `json:"developer_raw"`
	NormalBudget  int64 `json:"normal_budget_bytes"`
}

func ReadStoragePolicy(dir string) (StoragePolicy, error) {
	p := StoragePolicy{SchemaVersion: 1, NormalBudget: DefaultStorageBudget}
	b, err := os.ReadFile(filepath.Join(dir, "storage-policy.json"))
	if errors.Is(err, os.ErrNotExist) {
		return p, nil
	}
	if err != nil {
		return p, err
	}
	if err = json.Unmarshal(b, &p); err != nil {
		return p, err
	}
	if p.SchemaVersion != 1 || p.NormalBudget <= 0 {
		return p, errors.New("invalid observation storage policy")
	}
	return p, nil
}

func WriteStoragePolicy(dir string, p StoragePolicy) error {
	if p.SchemaVersion != 1 || p.NormalBudget <= 0 {
		return errors.New("invalid observation storage policy")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	return writeStorageJSON(filepath.Join(dir, "storage-policy.json"), p)
}

func (p StoragePolicy) Budget() int64 {
	if p.DeveloperRaw {
		return DeveloperStorageBudget
	}
	return p.NormalBudget
}
func (p StoragePolicy) observationBudget() int64 {
	if !p.DeveloperRaw {
		return p.NormalBudget
	}
	// Scale small explicit policies as well, while avoiding multiplication
	// overflow and keeping the production catalog small enough to compact.
	return min(p.NormalBudget, DeveloperObservationBudget/16) * 16
}
func (p StoragePolicy) StateBudget() int64   { return p.observationBudget() / 16 }
func (p StoragePolicy) DetailBudget() int64  { return p.observationBudget() * 3 / 8 }
func (p StoragePolicy) SummaryBudget() int64 { return p.observationBudget() / 2 }
func (p StoragePolicy) ArchiveBudget() int64 {
	return p.Budget() - p.StateBudget() - p.DetailBudget() - p.SummaryBudget()
}

func writeStorageJSON(path string, value any) error {
	b, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	return writeStorageBytes(path, append(b, '\n'))
}

func writeStorageBytes(path string, b []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".storage-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(b); err == nil {
		err = f.Sync()
	}
	err = errors.Join(err, f.Close())
	if err != nil {
		return err
	}
	if err = os.Rename(f.Name(), path); err != nil {
		return err
	}
	d, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// Charge actual file lengths rounded to filesystem blocks. Each tier includes
// its directory and files; disk metadata is covered by the state reservation.
func storageBytes(dir string) (int64, error) {
	var size int64
	err := filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("storage entry is a symlink: %s", path)
		}
		if info.IsDir() {
			size += 4096
			return nil
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("storage entry is not regular: %s", path)
		}
		size += storageCharge(info.Size())
		return nil
	})
	return size, err
}
func storageCharge(n int64) int64 {
	if n == 0 {
		return 4096
	}
	return (n + 4095) / 4096 * 4096
}
