// Package updateproof binds an upstream digest to installed bytes. A missing,
// expired or unreadable receipt always means the work must be done again.
package updateproof

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type Receipt struct {
	Source  string
	Local   string
	Version string
	At      time.Time
}

func Read(path string) Receipt {
	var r Receipt
	b, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(b, &r) != nil {
		return Receipt{}
	}
	return r
}

func (r Receipt) Matches(source, local string) bool {
	return source != "" && local != "" && r.Source == source && r.Local == local
}

func (r Receipt) Save(path string) error {
	r.At = time.Now().UTC()
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".receipt-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(b)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func Digest(s string) string {
	d, ok := strings.CutPrefix(s, "sha256:")
	if !ok || len(d) != 64 {
		return ""
	}
	if _, err := hex.DecodeString(d); err != nil {
		return ""
	}
	return strings.ToLower(d)
}

func File(path string) string {
	fi, err := os.Lstat(path)
	if err != nil || !fi.Mode().IsRegular() {
		return ""
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	h := sha256.New()
	if _, err = io.Copy(h, f); err != nil {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))
}

func Tree(root string) string {
	h := sha256.New()
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		digest := File(path)
		if digest == "" {
			return fmt.Errorf("unreadable file %s", path)
		}
		fmt.Fprintf(h, "%s\x00%s\x00", strings.TrimPrefix(path, root), digest)
		return nil
	})
	if err != nil {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))
}
