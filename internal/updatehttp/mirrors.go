package updatehttp

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

//go:embed mirrors.conf
var mirrorConfig string

var upstreams = map[string]string{
	"api":     "https://api.github.com",
	"release": "https://github.com",
	"raw":     "https://raw.githubusercontent.com",
}

func kindOf(origin string) string {
	for k, base := range upstreams {
		if strings.HasPrefix(origin, base+"/") {
			return k
		}
	}
	return ""
}

func mirrors(kind string) []string {
	if custom := strings.Fields(os.Getenv("LOCALCLASH_GITHUB_" + strings.ToUpper(kind) + "_MIRRORS")); len(custom) > 0 {
		return custom
	}
	for line := range strings.Lines(mirrorConfig) {
		cols := strings.Fields(line)
		if len(cols) < 2 || cols[0] != kind {
			continue
		}
		result := cols[1:]
		for i, h := range result {
			result[i] = "https://" + h
			if !strings.HasSuffix(h, ".jsdelivr.net/gh") {
				result[i] += "/" + upstreams[kind]
			}
		}
		return result
	}
	return nil
}

// A cache entry ranks a configured source. It can never introduce a URL.
// rpcd supplies a volatile directory shared by its successive Core processes.
func scorePath(kind, base string) string {
	dir := os.Getenv("LOCALCLASH_MIRROR_CACHE_DIR")
	if dir == "" || kind == "" {
		return ""
	}
	return filepath.Join(dir, fmt.Sprintf("%s-%x", kind, sha256.Sum256([]byte(base))))
}

func score(kind, base string) int {
	path := scorePath(kind, base)
	if path == "" {
		return 0
	}
	var state string
	var stamp int64
	f, err := os.Open(path)
	if err != nil {
		return 0
	}
	defer f.Close()
	if _, err := fmt.Fscan(io.LimitReader(f, 64), &state, &stamp); err != nil {
		return 0
	}
	age := time.Since(time.Unix(stamp, 0))
	if age < 0 {
		return 0
	}
	if state == "ok" && age < 10*time.Minute {
		return 1
	}
	if state == "bad" && age < 2*time.Minute {
		return -1
	}
	return 0
}

func note(kind, base string, ok bool) {
	path := scorePath(kind, base)
	if path == "" {
		return
	}
	dir := filepath.Dir(path)
	if os.MkdirAll(dir, 0700) != nil {
		return
	}
	f, err := os.CreateTemp(dir, ".health-*")
	if err != nil {
		return
	}
	defer os.Remove(f.Name())
	state := "bad"
	if ok {
		state = "ok"
	}
	_, err = fmt.Fprintf(f, "%s %d\n", state, time.Now().Unix())
	if f.Close() == nil && err == nil {
		_ = os.Rename(f.Name(), path)
	}
}

type source struct {
	base, url string
	rank      int
}

func sources(origin string) []source {
	kind := kindOf(origin)
	switch strings.ToLower(strings.TrimSpace(os.Getenv("LOCALCLASH_GITHUB_MIRROR"))) {
	case "0", "false", "off", "none", "direct":
		kind = ""
	}
	if kind == "" {
		return []source{{url: origin}}
	}
	path := strings.TrimPrefix(origin, upstreams[kind]+"/")
	var out []source
	seen := map[string]bool{origin: true}
	for _, base := range mirrors(kind) {
		base = strings.TrimRight(base, "/")
		u := base + "/" + path
		if kind == "raw" && strings.HasSuffix(base, ".jsdelivr.net/gh") {
			if p := strings.SplitN(path, "/", 4); len(p) == 4 {
				u = base + "/" + p[0] + "/" + p[1] + "@" + p[2] + "/" + p[3]
			}
		}
		if !seen[u] {
			out = append(out, source{base, u, score(kind, base)})
			seen[u] = true
		}
	}
	out = append(out, source{upstreams[kind], origin, score(kind, upstreams[kind])})
	slices.SortStableFunc(out, func(a, b source) int { return b.rank - a.rank })
	return out
}

func URLs(origin string) []string {
	var out []string
	for _, s := range sources(origin) {
		out = append(out, s.url)
	}
	return out
}

// Record only completed, validated downloads. Cancelled transfers and the
// preferred proxy path do not describe ordinary mirror reachability.
func Record(ctx context.Context, origin, candidate string, ok bool) {
	if ctx.Err() != nil || ctx.Value(requestTransportKey{}) != nil || os.Getenv("LOCALCLASH_MIRROR_CACHE_DIR") == "" {
		return
	}
	for _, s := range sources(origin) {
		if candidate == s.url && s.base != "" {
			note(kindOf(origin), s.base, ok)
			return
		}
	}
}

// Metadata races at most three independent readers, never large archives.
// read must validate the requested object and keep all partial state local.
func Metadata[T any](ctx context.Context, origin string, read func(context.Context, string) (T, error)) (T, error) {
	var zero T
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	// Metadata is small. A source that only sends headers or trickles
	// an invalid body must not hold a slot indefinitely.
	attempt := func(parent context.Context, url string) (T, error) {
		reqCtx, stop := context.WithTimeout(parent, 5*time.Second)
		defer stop()
		return read(reqCtx, url)
	}
	if proxy := ctx.Value(preferredTransportKey{}); proxy != nil {
		value, err := attempt(context.WithValue(ctx, requestTransportKey{}, proxy), origin)
		if err == nil {
			return value, nil
		}
		if ctx.Err() != nil {
			return zero, ctx.Err()
		}
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	pending := sources(origin)
	// Try explicit overrides before contacting the public origin. With the
	// defaults the origin competes alongside the first two healthy mirrors.
	kind := kindOf(origin)
	explicit := strings.TrimSpace(os.Getenv("LOCALCLASH_GITHUB_"+strings.ToUpper(kind)+"_MIRRORS")) != ""
	if i := slices.IndexFunc(pending, func(s source) bool { return s.url == origin }); i >= 0 {
		direct := pending[i]
		if explicit || (i > 2 && direct.rank == 0) {
			pending = slices.Delete(pending, i, i+1)
			pos := len(pending)
			if !explicit {
				pos = 2
			}
			pending = slices.Insert(pending, pos, direct)
		}
	}
	type reply struct {
		s     source
		value T
		err   error
	}
	done := make(chan reply, 3)
	active := 0
	var last error
	for len(pending) > 0 || active > 0 {
		for active < 3 && len(pending) > 0 {
			s := pending[0]
			if active > 0 && ((explicit && s.url == origin) || s.rank < 0) {
				break
			}
			pending = pending[1:]
			active++
			go func() {
				v, err := attempt(ctx, s.url)
				done <- reply{s, v, err}
			}()
		}
		select {
		case <-ctx.Done():
			return zero, ctx.Err()
		case r := <-done:
			active--
			if ctx.Err() != nil {
				return zero, ctx.Err()
			}
			if r.s.base != "" {
				note(kind, r.s.base, r.err == nil)
			}
			if r.err == nil {
				return r.value, nil
			}
			last = errors.Join(last, r.err)
			fmt.Fprintf(os.Stderr, "download: %s metadata rejected: %v\n", kind, r.err)
		}
	}
	return zero, last
}
