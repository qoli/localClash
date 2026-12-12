package updatehttp

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestMetadataRace(t *testing.T) {
	t.Setenv("LOCALCLASH_MIRROR_CACHE_DIR", t.TempDir())
	t.Setenv("LOCALCLASH_GITHUB_MIRROR", "")
	t.Setenv("LOCALCLASH_GITHUB_API_MIRRORS", "https://slow.test https://broken.test https://blocked.test https://working.test")
	const origin = "https://api.github.com/repos/test/release"
	ctx, stop := context.WithTimeout(t.Context(), 2*time.Second)
	defer stop()
	started := make(chan struct{}, 2)
	stopped := make(chan struct{}, 2)
	var active, peak atomic.Int32
	got, err := Metadata(ctx, origin, func(ctx context.Context, url string) (string, error) {
		n := active.Add(1)
		defer active.Add(-1)
		for max := peak.Load(); max < n; max = peak.Load() {
			if peak.CompareAndSwap(max, n) {
				break
			}
		}
		switch {
		case strings.HasPrefix(url, "https://working.test/"):
			return "valid", nil
		case strings.HasPrefix(url, "https://broken.test/"):
			for range 2 {
				select {
				case <-started:
				case <-ctx.Done():
					return "", ctx.Err()
				}
			}
			return "", errors.New("invalid release")
		case url == origin:
			return "", errors.New("unexpected origin")
		default:
			started <- struct{}{}
			<-ctx.Done()
			stopped <- struct{}{}
			return "", ctx.Err()
		}
	})
	if err != nil || got != "valid" || peak.Load() != 3 {
		t.Fatalf("got %q err=%v peak=%d", got, err, peak.Load())
	}
	for range 2 {
		select {
		case <-stopped:
		case <-ctx.Done():
			t.Fatal("loser was not cancelled")
		}
	}
	if score("api", "https://working.test") != 1 || score("api", "https://broken.test") != -1 || score("api", "https://slow.test") != 0 {
		t.Fatal("incorrect health after race")
	}
}

func TestSourceHealth(t *testing.T) {
	t.Setenv("LOCALCLASH_MIRROR_CACHE_DIR", t.TempDir())
	t.Setenv("LOCALCLASH_GITHUB_MIRROR", "")
	const base = "https://same.test"
	const url = "https://github.com/test/file"
	t.Setenv("LOCALCLASH_GITHUB_RELEASE_MIRRORS", base+" https://other.test")
	Record(t.Context(), url, base+"/test/file", false)
	if got := URLs(url); got[len(got)-1] != base+"/test/file" || score("api", base) != 0 {
		t.Fatalf("cooldown leaked or removed fallback: %v", got)
	}
	for _, tc := range []struct {
		state     string
		age, want int
	}{{"ok", 20, 1}, {"bad", 121, 0}, {"ok", 601, 0}, {"bad", -60, 0}, {"https://unknown.test", 0, 0}} {
		line := fmt.Sprintf("%s %d\n", tc.state, time.Now().Unix()-int64(tc.age))
		if err := os.WriteFile(scorePath("release", base), []byte(line), 0600); err != nil {
			t.Fatal(err)
		}
		if got := score("release", base); got != tc.want {
			t.Fatalf("score %q got %d", line, got)
		}
	}
	t.Setenv("LOCALCLASH_GITHUB_MIRROR", "off")
	if got := URLs(url); len(got) != 1 || got[0] != url {
		t.Fatal(got)
	}
}
