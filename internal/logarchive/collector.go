package logarchive

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"localclash/internal/mihomoapi"
)

var querySecret = regexp.MustCompile(`(?i)(https?://[^\s?]+)\?[^\s]+`)
var namedSecret = regexp.MustCompile(`(?i)(authorization|password|passwd|token|secret)([=: ]+)([^\s,;]+)`)
var authSecret = regexp.MustCompile(`(?i)(authorization[=: ]+)(?:(?:bearer|basic)\s+)?[^\s,;]+`)
var urlCredentials = regexp.MustCompile(`(?i)(https?://)[^\s/@]+@`)

func redact(s string) string {
	for _, prefix := range []string{"[SmartExternalReward] ", "[SmartFallback] ", "[SmartObservation] ", "[SmartThroughput] ", "[TrafficSample] ", "[LocalClashRewardDecision] ", "[LocalClashRewardSnapshot] "} {
		if i := strings.Index(s, prefix); i >= 0 {
			var value any
			raw := s[i+len(prefix):]
			if decodeRedactionInput(prefix, raw, &value) {
				data, err := json.Marshal(redactJSON(value))
				if err == nil {
					return redactText(s[:i]) + prefix + string(data)
				}
			}
		}
	}
	return redactText(s)
}

func decodeRedactionInput(prefix, raw string, v *any) bool {
	// Keep existing snapshot serialization stable. A fallback dial ID may
	// occupy all 64 bits, so never round it through a JSON float64.
	if prefix != "[SmartFallback] " && prefix != "[TrafficSample] " && prefix != "[SmartExternalReward] " {
		return json.Unmarshal([]byte(raw), v) == nil
	}
	d := json.NewDecoder(strings.NewReader(raw))
	d.UseNumber()
	return d.Decode(v) == nil && strings.TrimSpace(raw[d.InputOffset():]) == ""
}

func redactJSON(value any) any {
	switch v := value.(type) {
	case string:
		return redactText(v)
	case []any:
		for i, item := range v {
			v[i] = redactJSON(item)
		}
	case map[string]any:
		for key, item := range v {
			switch strings.ToLower(key) {
			case "authorization", "password", "passwd", "token", "secret":
				v[key] = "<redacted>"
			default:
				v[key] = redactJSON(item)
			}
		}
	}
	return value
}

func redactText(s string) string {
	named := mayHaveNamedSecret(s)
	if named {
		s = authSecret.ReplaceAllString(s, "${1}<redacted>")
	}
	if strings.Contains(s, "://") {
		if strings.Contains(s, "@") {
			s = urlCredentials.ReplaceAllString(s, "${1}<redacted>@")
		}
		if strings.Contains(s, "?") {
			s = querySecret.ReplaceAllString(s, "${1}?<redacted>")
		}
	}
	if named {
		s = namedSecret.ReplaceAllString(s, "${1}${2}<redacted>")
	}
	return s
}

// All names in authSecret and namedSecret end in n, d or t immediately
// before a separator. Keep non-ASCII endings for the regexp's Unicode fold.
// This only rules out impossible matches. The regexps still do all masking.
func mayHaveNamedSecret(s string) bool {
	for i := 1; i < len(s); i++ {
		switch s[i] {
		case '=', ':', ' ':
			c := s[i-1] | 0x20
			if c >= 0x80 || c == 'n' || c == 'd' || c == 't' {
				return true
			}
		}
	}
	return false
}

// Run is an independent collector. Storage errors terminate only this process.
// Source disconnections reconnect every five seconds and are explicitly marked.
// The upstream stream is lossy and has no sequence numbers: complete coverage
// cannot be inferred, even when this collector reports no local drops.
func Run(ctx context.Context, config, dir string) error {
	return RunWithObserver(ctx, config, dir, nil)
}

// RunWithObserver durably consumes each segment before retention removes it.
// The writer keeps the closed segment in place until the callback succeeds,
// then takes the exclusive retirement lease to remove it. A consumption error
// preserves the source and stops collection, just like an archive write error.
func RunWithObserver(ctx context.Context, config, dir string, beforeRemove func(string) error) (result error) {
	return runCollector(ctx, dir, beforeRemove, func(ctx context.Context, emit func(Record)) {
		collect(ctx, config, emit)
	})
}

type StoragePolicy struct {
	Budget  int64
	Window  time.Duration
	KeepRaw bool
}

// RunWithStorage uses the Core-owned persisted policy, refreshed on the
// existing sweep. Mode changes do not restart MCP or the Mihomo runtime.
func RunWithStorage(ctx context.Context, config, dir string, beforeRemove func(string) error, policy func() (StoragePolicy, error), observation func(string) bool) error {
	return RunWithStorageSource(ctx, config, dir, beforeRemove, policy, observation, nil)
}

// Local observations share the archive's queue, redaction, retention and
// shutdown drain. They never travel through the Mihomo controller PUT.
func RunWithStorageSource(ctx context.Context, config, dir string, beforeRemove func(string) error, policy func() (StoragePolicy, error), observation func(string) bool, local func(context.Context, func(Record))) error {
	return runPolicyCollector(ctx, dir, beforeRemove, func(ctx context.Context, emit func(Record)) {
		if local == nil {
			collect(ctx, config, emit)
			return
		}
		var sources sync.WaitGroup
		sources.Add(1)
		go func() { defer sources.Done(); collect(ctx, config, emit) }()
		local(ctx, func(r Record) { r.Message = redact(r.Message); emit(r) })
		sources.Wait()
	}, policy, observation)
}

func runCollector(ctx context.Context, dir string, beforeRemove func(string) error, source func(context.Context, func(Record))) (result error) {
	return runPolicyCollector(ctx, dir, beforeRemove, source, nil, nil)
}

func runPolicyCollector(ctx context.Context, dir string, beforeRemove func(string) error, source func(context.Context, func(Record)), readPolicy func() (StoragePolicy, error), observation func(string) bool) (result error) {
	if dir == "" {
		return errors.New("log archive directory is required")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("log archive must be a real directory")
	}
	unlock, err := lockArchive(dir)
	if err != nil {
		return err
	}
	defer unlock()
	policy := StoragePolicy{Budget: Budget, Window: Window, KeepRaw: true}
	previousRaw := true
	if readPolicy != nil {
		policy, err = readPolicy()
		if err != nil {
			return err
		}
		previousRaw, err = readArchiveMode(dir)
		if err != nil {
			return err
		}
	}
	a, err := openRetainingPolicyArchive(dir, time.Now(), beforeRemove, policy.Budget, policy.Window, readPolicy != nil && policy.KeepRaw)
	if err != nil {
		return err
	}
	if readPolicy != nil {
		if err := a.applyStoragePolicy(previousRaw, policy); err != nil {
			a.close()
			return err
		}
	}
	ctx, cancel := context.WithCancel(ctx)
	queue := make(chan Record, 1024)
	abort := make(chan struct{})
	producerDone := make(chan struct{})
	emit := func(r Record) {
		select {
		case queue <- r:
		case <-abort:
		}
	}
	defer func() {
		cancel()
		close(abort)
		<-producerDone
		result = errors.Join(result, a.close())
	}()
	go func() {
		defer close(producerDone)
		defer close(queue)
		source(ctx, emit)
	}()
	if err := a.append(Record{ReceivedAt: time.Now().UTC(), Kind: "gap", Reason: "collector_started_prior_coverage_unknown"}); err != nil {
		return err
	}
	ticker := time.NewTicker(SweepInterval)
	defer ticker.Stop()
	stopping := ctx.Done()
	var batch []Record
	for {
		select {
		case <-stopping:
			// Stop the HTTP source, then finish all records already handed to
			// emit. Only a storage failure aborts an in-flight queue send.
			cancel()
			stopping = nil
		case <-ticker.C:
			if readPolicy != nil {
				next, err := readPolicy()
				if err != nil {
					return err
				}
				if err := a.applyStoragePolicy(policy.KeepRaw, next); err != nil {
					return err
				}
				policy = next
			}
			if err := a.prune(time.Now()); err != nil {
				return err
			}
		case r, ok := <-queue:
			if !ok {
				return nil
			}
			batch = append(batch[:0], r)
			// Drain only what is already queued. A continuous source cannot
			// starve cancellation or retention, and memory remains bounded.
			for range len(queue) {
				batch = append(batch, <-queue)
			}
			// Timestamp on receipt, not disk-write time. Old queued data is never
			// relabeled as fresh after a long pause.
			cutoff := time.Now().Add(-policy.Window + 2*time.Minute)
			var expired uint64
			kept := batch[:0]
			for _, record := range batch {
				if !policy.KeepRaw && record.Kind == "log" && observation != nil && !observation(record.Message) {
					continue
				}
				if record.ReceivedAt.Before(cutoff) {
					expired++
					continue
				}
				kept = append(kept, record)
			}
			if expired > 0 {
				kept = append(kept, Record{ReceivedAt: time.Now().UTC(), Kind: "gap", Reason: "collector_records_expired_before_write", Count: expired})
			}
			if err := a.appendBatch(kept); err != nil {
				return err
			}
		}
		if a.evicted > 0 {
			n := a.evicted
			a.evicted = 0
			if err := a.append(Record{ReceivedAt: time.Now().UTC(), Kind: "gap", Reason: "capacity_evicted_segments", Count: n}); err != nil {
				return err
			}
		}
	}
}

func (a *archive) applyStoragePolicy(previousRaw bool, next StoragePolicy) error {
	if next.Budget < segmentLimit || next.Window <= 0 {
		return errors.New("invalid archive storage policy")
	}
	if previousRaw && next.KeepRaw && next.Budget < a.budget && a.used() > next.Budget {
		return fmt.Errorf("raw archive reservation decreased: used %d bytes, requested budget %d bytes; source files preserved", a.used(), next.Budget)
	}
	if previousRaw && !next.KeepRaw {
		for len(a.segments) > 0 {
			if err := a.removeFirst(); err != nil {
				return err
			}
		}
	}
	a.budget, a.window = next.Budget, next.Window
	for a.used() > a.budget {
		if err := a.removeFirst(); err != nil {
			return err
		}
		a.evicted++
	}
	return writeArchiveMode(a.dir, next.KeepRaw)
}

func readArchiveMode(dir string) (bool, error) {
	data, err := os.ReadFile(filepath.Join(dir, "archive-mode.json"))
	// Pre-policy collectors persisted full raw data. This is their explicit
	// upgrade state, including a switch changed while the collector was down.
	if errors.Is(err, os.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	var mode struct {
		Version int   `json:"version"`
		Raw     *bool `json:"raw"`
	}
	if err := json.Unmarshal(data, &mode); err != nil {
		return false, err
	}
	if mode.Version != 1 || mode.Raw == nil {
		return false, errors.New("invalid archive mode metadata")
	}
	return *mode.Raw, nil
}

func writeArchiveMode(dir string, raw bool) error {
	data, _ := json.Marshal(map[string]any{"version": 1, "raw": raw})
	f, err := os.CreateTemp(dir, ".archive-mode-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	err = errors.Join(err, f.Close())
	if err != nil {
		return err
	}
	if err := os.Rename(f.Name(), filepath.Join(dir, "archive-mode.json")); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

func streamClient() *http.Client {
	transport := &http.Transport{Proxy: nil, DialContext: (&net.Dialer{Timeout: 5 * time.Second}).DialContext, DisableKeepAlives: true}
	return &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func collect(ctx context.Context, config string, emit func(Record)) {
	Feed(ctx, config, func(r Record) { r.Message = redact(r.Message); emit(r) })
}

// Feed delivers controller frames to an in-process consumer. No raw record
// may escape to storage before DevArchive has applied redaction.
func Feed(ctx context.Context, config string, emit func(Record)) {
	client := streamClient()
	defer client.CloseIdleConnections()
	unavailable := false
	for ctx.Err() == nil {
		err := streamRaw(ctx, client, config, func(r Record) {
			if unavailable {
				emit(Record{ReceivedAt: time.Now().UTC(), Kind: "state", Reason: "stream_reconnected"})
				unavailable = false
			}
			emit(r)
		})
		if ctx.Err() != nil {
			return
		}
		if err != nil && !unavailable {
			emit(Record{ReceivedAt: time.Now().UTC(), Kind: "gap", Reason: "stream_disconnected_or_unavailable", Message: redact(err.Error())})
			unavailable = true
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Second):
		}
	}
}

func streamRaw(ctx context.Context, httpClient *http.Client, config string, emit func(Record)) error {
	c, err := mihomoapi.NewFromConfig(config)
	if err != nil {
		return err
	}
	return streamController(ctx, httpClient, c, "", emit, nil)
}

// StreamTraffic reads only live traffic windows. There is no archive replay,
// log-level mutation or subscription to the isolated probe process.
func StreamTraffic(ctx context.Context, c *mihomoapi.Client, emit func(Record)) error {
	return WatchTraffic(ctx, c, emit, nil)
}

// WatchTraffic also signals stream liveness without exposing unrelated payloads.
func WatchTraffic(ctx context.Context, c *mihomoapi.Client, emit func(Record), pulse func()) error {
	if c == nil {
		return errors.New("missing shadow controller")
	}
	client := streamClient()
	defer client.CloseIdleConnections()
	return streamController(ctx, client, c, "[TrafficSample] ", func(r Record) { r.Message = redact(r.Message); emit(r) }, pulse)
}

func streamController(ctx context.Context, httpClient *http.Client, c *mihomoapi.Client, prefix string, emit func(Record), pulse func()) error {
	u := url.URL{Scheme: "http", Host: c.Controller, Path: "/logs", RawQuery: "level=debug"}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return err
	}
	if c.Secret != "" {
		req.Header.Set("Authorization", "Bearer "+c.Secret)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("log stream HTTP %d", resp.StatusCode)
	}
	scanner := bufio.NewScanner(resp.Body)
	limit := 1 << 20 // A single batched traffic sample may exceed a regular log line.
	scanner.Buffer(make([]byte, 4096), limit)
	for scanner.Scan() {
		var line struct {
			Type    string `json:"type"`
			Payload string `json:"payload"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &line); err != nil {
			return errors.New("malformed controller log frame")
		}
		if line.Type == "" || line.Payload == "" {
			return errors.New("controller log frame lacks type or payload")
		}
		if pulse != nil {
			pulse()
		}
		if !strings.HasPrefix(line.Payload, prefix) {
			continue
		}
		if c.Secret != "" {
			line.Payload = strings.ReplaceAll(line.Payload, c.Secret, "<redacted>")
		}
		emit(Record{ReceivedAt: time.Now().UTC(), Kind: "log", Level: line.Type, Message: line.Payload})
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	return io.EOF
}

func stream(ctx context.Context, client *http.Client, config string, emit func(Record)) error {
	return streamRaw(ctx, client, config, func(r Record) { r.Message = redact(r.Message); emit(r) })
}
