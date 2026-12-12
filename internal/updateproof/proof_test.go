package updateproof

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReceiptRejectsMissingAndUntrustedInputs(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "updates", "check.json")
	if Read(path).Matches("", "") {
		t.Fatal("empty receipt matched")
	}
	expected := strings.Repeat("b", 64)
	if Digest("sha256:"+expected) != expected {
		t.Fatal("valid digest rejected")
	}
	for _, bad := range []string{expected, "sha256:" + expected[:62], "sha256:" + strings.Repeat("z", 64)} {
		if Digest(bad) != "" {
			t.Fatalf("accepted %q", bad)
		}
	}
	proof := Receipt{Source: expected, Local: "installed"}
	if err := proof.Save(path); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("permissions: %v %v", info, err)
	}
	saved := Read(path)
	if saved.At.IsZero() || !saved.Matches(expected, "installed") || saved.Matches(expected, "tampered") || saved.Matches("different", "installed") {
		t.Fatalf("identity: %+v", saved)
	}
	if err := os.Symlink(path, filepath.Join(root, "alias")); err != nil {
		t.Fatal(err)
	}
	if Tree(root) != "" {
		t.Fatal("unexpected symlink accepted")
	}
	if err := os.WriteFile(path, []byte("partial"), 0600); err != nil {
		t.Fatal(err)
	}
	if Read(path).Matches(expected, "installed") {
		t.Fatal("corrupt receipt matched")
	}
}
