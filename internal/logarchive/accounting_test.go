package logarchive

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func checkAccounting(t *testing.T, a *archive) {
	t.Helper()
	n := a.overhead
	for _, s := range a.segments {
		n += charge(s.size)
		if s.minute.Before(a.oldest) {
			t.Fatalf("oldest %v skips %v", a.oldest, s.minute)
		}
		info, err := os.Stat(s.path)
		if err != nil || info.Size() != s.size {
			t.Fatalf("segment size %d: %v %v", s.size, info, err)
		}
	}
	if n != a.used() || n > a.budget {
		t.Fatalf("charged=%d recomputed=%d budget=%d", a.used(), n, a.budget)
	}
}

func TestArchiveAccountingSurvivesRotationAndReload(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "other"), make([]byte, 4100), 0600); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	for pass := 0; pass < 2; pass++ {
		a, err := openPolicyArchive(dir, now, nil, segmentLimit*2, Window)
		if err != nil {
			t.Fatal(err)
		}
		// Retirement may have created the lease file since the first open.
		overhead := int64(8192)
		if _, err := os.Stat(filepath.Join(dir, "segments.lock")); err == nil {
			overhead += charge(0)
		}
		if a.overhead != overhead {
			t.Fatal(a.overhead)
		}
		checkAccounting(t, a)
		for i := 0; i < 135; i++ {
			size := []int{1, 3980, 4096, 8193, 30900}[i%5]
			if err := a.append(Record{ReceivedAt: now, Kind: "log", Message: strings.Repeat("x", size)}); err != nil {
				t.Fatal(err)
			}
			checkAccounting(t, a)
		}
		if a.evicted == 0 {
			t.Fatal("expected quota eviction")
		}
		if err := a.close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestPruneClockRollbackWindowAndRetirementFailure(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	a, err := openArchive(t.TempDir(), now)
	if err != nil {
		t.Fatal(err)
	}
	defer a.close()
	for _, minutes := range []int{-5, 0, -6, -1, -4} {
		if err := a.append(Record{ReceivedAt: now.Add(time.Duration(minutes) * time.Minute), Kind: "log"}); err != nil {
			t.Fatal(err)
		}
	}
	calls := 0
	stop := errors.New("retirement refused")
	a.beforeRemove = func(string) error {
		calls++
		if calls == 2 {
			return stop
		}
		return nil
	}
	a.window = 5 * time.Minute
	if err := a.prune(now); !errors.Is(err, stop) {
		t.Fatal(err)
	}
	if len(a.segments) != 4 {
		t.Fatal(len(a.segments))
	}
	checkAccounting(t, a)
	if err := a.prune(now); err != nil {
		t.Fatal(err)
	}
	if calls != 4 || len(a.segments) != 2 || !a.oldest.Equal(now.Add(-time.Minute)) {
		t.Fatal(calls, a.segments)
	}
	checkAccounting(t, a)
	if err := a.append(Record{ReceivedAt: now.Add(-3 * time.Minute), Kind: "log"}); err != nil {
		t.Fatal(err)
	}
	if err := a.prune(now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if len(a.segments) != 2 {
		t.Fatal(a.segments)
	}
	checkAccounting(t, a)
}

func FuzzRedactionFastPath(f *testing.F) {
	for _, s := range []string{"authorization: Bearer key", "AUTHORIZATION=Basic value", "https://user:pass@server/path?key=secret", "PaſſWd=x, TOKEN: data; Secret abc", "httpſ://u@h?x", "密碼 password=value", "t=1", "passWORD=a secret=b", "token=http://host/?t=1", "😀", ""} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		want := authSecret.ReplaceAllString(s, "${1}<redacted>")
		want = urlCredentials.ReplaceAllString(want, "${1}<redacted>@")
		want = querySecret.ReplaceAllString(want, "${1}?<redacted>")
		want = namedSecret.ReplaceAllString(want, "${1}${2}<redacted>")
		if got := redactText(s); got != want {
			t.Fatalf("redaction differs for %q: got %q, want %q", s, got, want)
		}
	})
}

func BenchmarkArchiveRetention(b *testing.B) {
	for _, n := range []int{8, 28000} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			a := new(archive)
			now := time.Now().UTC()
			for i := 0; i < n; i++ {
				a.addSegment(segment{minute: now, size: segmentLimit})
			}
			for b.Loop() {
				if err := a.prune(now); err != nil {
					b.Fatal(err)
				}
				if a.used() != int64(n)*segmentLimit {
					b.Fatal(a.used())
				}
			}
		})
	}
}
