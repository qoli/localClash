package mihomotest

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

var skippedRuntimeNames = map[string]bool{
	// Runtime-only Smart state must neither leave the live directory nor
	// invalidate the config-test attestation on every history checkpoint.
	"smart-endpoint.key":          true,
	"smart-endpoint-history.json": true,
	"logs":                        true,
	"mihomo.log":                  true,
	"ui":                          true,
}

func SnapshotRuntimeDir(sourceDir, tempPattern string) (string, func(), error) {
	if tempPattern == "" {
		tempPattern = "localclash-mihomo-test-*"
	}
	targetDir, err := os.MkdirTemp("", tempPattern)
	if err != nil {
		return "", func() {}, err
	}
	cleanup := func() { _ = os.RemoveAll(targetDir) }
	if sourceDir == "" {
		return targetDir, cleanup, nil
	}
	info, err := os.Stat(sourceDir)
	if err != nil {
		if os.IsNotExist(err) {
			return targetDir, cleanup, nil
		}
		cleanup()
		return "", func() {}, err
	}
	if !info.IsDir() {
		cleanup()
		return "", func() {}, &os.PathError{Op: "snapshot", Path: sourceDir, Err: os.ErrInvalid}
	}
	if err := copyRuntimeArtifacts(sourceDir, targetDir); err != nil {
		cleanup()
		return "", func() {}, err
	}
	return targetDir, cleanup, nil
}

func copyRuntimeArtifacts(sourceDir, targetDir string) error {
	entries, err := os.ReadDir(sourceDir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if shouldSkipRuntimeName(entry.Name()) || entry.Type()&os.ModeSymlink != 0 {
			continue
		}
		sourcePath := filepath.Join(sourceDir, entry.Name())
		targetPath := filepath.Join(targetDir, entry.Name())
		if entry.IsDir() {
			if err := copyRuntimeDir(sourcePath, targetPath); err != nil {
				return err
			}
			continue
		}
		if err := copyRuntimeFile(sourcePath, targetPath); err != nil {
			return err
		}
	}
	return nil
}

func shouldSkipRuntimeName(name string) bool {
	return skippedRuntimeNames[name] || strings.HasPrefix(name, "cache.db") || strings.HasPrefix(name, ".endpoint-key-") || strings.HasPrefix(name, ".smart-history-")
}

func copyRuntimeDir(sourceDir, targetDir string) error {
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		return err
	}
	return copyRuntimeArtifacts(sourceDir, targetDir)
}

func copyRuntimeFile(sourcePath, targetPath string) error {
	info, err := os.Stat(sourcePath)
	if err != nil {
		return err
	}
	data, err := os.ReadFile(sourcePath)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(targetPath), 0o755); err != nil {
		return err
	}
	perm := info.Mode().Perm()
	if perm == 0 {
		perm = 0o644
	}
	return os.WriteFile(targetPath, data, perm)
}

// runtimeMaterialsSHA256 follows the isolated snapshot's inclusion rules. The
// attestation is an output of the test and is verified separately on reuse.
func runtimeMaterialsSHA256(dir string) (string, error) {
	// When Mihomo may read files outside its runtime, the snapshot alone
	// cannot establish that every input is unchanged.
	allowExternal, _ := strconv.ParseBool(os.Getenv("SKIP_SAFE_PATH_CHECK"))
	if allowExternal || strings.TrimSpace(os.Getenv("SAFE_PATHS")) != "" {
		return "", nil
	}
	h := sha256.New()
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || path == dir {
			return err
		}
		if shouldSkipRuntimeName(entry.Name()) || entry.Type()&os.ModeSymlink != 0 || path == DefaultAttestationPath(dir) {
			if entry.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		value := "dir"
		if !entry.IsDir() {
			value, err = sha256File(path)
			if err != nil {
				return err
			}
		}
		fmt.Fprintf(h, "%s\x00%s\x00", rel, value)
		return nil
	})
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
