package logarchive

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDeveloperRetentionAndCapacity(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "archive")
	now := time.Now().UTC().Truncate(time.Minute)
	a, err := OpenDev(dir, now, 2*segmentLimit)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 60; i++ {
		if err := a.Append([]Record{{Kind: "log", ReceivedAt: now, Message: strings.Repeat("x", 16<<10)}}); err != nil {
			t.Fatal(err)
		}
		if a.a.used() > 2*segmentLimit {
			t.Fatal("archive over quota")
		}
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	b, err := OpenDev(dir, now.Add(47*time.Hour), 2*segmentLimit)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if len(b.a.segments) == 0 {
		t.Fatal("early eviction")
	}
	if err := b.Prune(now.Add(48 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	files, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if filepath.Ext(f.Name()) == ".jsonl" {
			t.Error("expired archive retained")
		}
	}
}
