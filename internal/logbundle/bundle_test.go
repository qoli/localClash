package logbundle

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeFile(t *testing.T, root, name, data string) {
	t.Helper()
	path := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
}

func exportFiles(t *testing.T, opts Options) (map[string]string, Manifest) {
	t.Helper()
	var out bytes.Buffer
	if err := Write(context.Background(), &out, opts); err != nil {
		t.Fatal(err)
	}
	zr, err := zip.NewReader(bytes.NewReader(out.Bytes()), int64(out.Len()))
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	for _, file := range zr.File {
		r, err := file.Open()
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(r) // Also verifies the ZIP CRC.
		r.Close()
		if err != nil {
			t.Fatal(err)
		}
		files[file.Name] = string(data)
	}
	var m Manifest
	if err := json.Unmarshal([]byte(files["manifest.json"]), &m); err != nil {
		t.Fatal(err)
	}
	return files, m
}

func TestExportFiltersRetainedLogsAndRecordsMissingCoverage(t *testing.T) {
	root, platform := t.TempDir(), t.TempDir()
	now := time.Date(2026, 12, 10, 16, 0, 0, 0, time.UTC)
	since := now.Add(-MaxWindow)
	var lines []string
	for i, at := range []time.Time{since.Add(-time.Nanosecond), since, now.Add(-time.Nanosecond), now, now.Add(time.Hour)} {
		data, _ := json.Marshal(map[string]any{"ts": at.Format(time.RFC3339Nano), "event": i})
		lines = append(lines, string(data))
	}
	writeFile(t, root, ".runtime/logs/watchdog.jsonl", strings.Join(lines, "\n")+"\nuntimed original failure\n{\"partial\":")
	writeFile(t, root, ".runtime/mcp-tasks/task.log", lines[1]+"\n")
	writeFile(t, root, ".runtime/mihomo/mihomo.log", `time="2026-12-10T15:00:00Z" level=warning msg="DNS timeout"`+"\n")
	writeFile(t, platform, "helper.log", "2026-12-10T15:01:00Z "+strings.Repeat("x", 100000)+"\n")
	writeFile(t, platform, "takeover-status.json", `{"ok":true,"status":{"dns":{"probe":{"state":"failed","error":"119.29.29.29:53 timeout"}}}}`)
	writeFile(t, platform, "system.log", now.Add(-time.Hour).UTC().Format("Mon Jan _2 15:04:05 2006")+" daemon.err dnsmasq: upstream unreachable\n")
	files, m := exportFiles(t, Options{WorkDir: root, DiagnosticsDir: platform, Window: MaxWindow, Now: now, Version: "candidate"})
	if !m.Since.Equal(since) || !m.Until.Equal(now) || m.MaxWindowSeconds != 43200 || m.CoverageComplete || m.DeveloperRaw {
		t.Fatalf("wrong window or coverage: %+v", m)
	}
	got := files["logs/watchdog.jsonl"]
	if got != lines[1]+"\n"+lines[2]+"\n" {
		t.Fatalf("timestamp boundaries: %s", got)
	}
	if !strings.Contains(files["logs/mihomo.log"], "DNS timeout") || len(files["logs/helper.log"]) < 100000 || !strings.Contains(files["logs/system.log"], "upstream unreachable") || !strings.Contains(files["logs/tasks.jsonl"], `"event":1`) {
		t.Fatal("retained source was lost or arbitrarily truncated")
	}
	if !strings.Contains(files["diagnostics/takeover-status.json"], "119.29.29.29:53 timeout") {
		t.Fatal("DNS diagnosis lost")
	}
	for _, s := range m.Sources {
		if s.Name == "logs/system.log" && (s.FirstAt == nil || !s.FirstAt.Equal(now.Add(-time.Hour))) {
			t.Fatalf("system log timezone was shifted: %+v", s)
		}
		if s.Name == "logs/watchdog.jsonl" && (s.Records != 2 || s.OutsideWindow != 3 || s.UntimedLines != 1 || s.PartialLines != 1 || !s.FirstAt.Equal(since)) {
			t.Fatalf("wrong omission report: %+v", s)
		}
		if s.Name == "logs/mihomo-controller.jsonl" && (s.Available || len(s.Errors) == 0) {
			t.Fatalf("missing source reported as present: %+v", s)
		}
	}
}

func TestExportRedactsAllSourcesAndUsesReceiptClock(t *testing.T) {
	root, platform := t.TempDir(), t.TempDir()
	now := time.Date(2026, 12, 10, 16, 0, 0, 0, time.UTC)
	writeFile(t, root, ".runtime/mihomo/config.yaml", "secret: controller with spaces\ndns:\n  nameserver: [119.29.29.29]\nproxies: [{name: private-node, password: private-proxy-password}]\n")
	writeFile(t, root, ".runtime/observations/smart/storage-policy.json", `{"schema_version":1,"developer_raw":true,"normal_budget_bytes":67108864}`)
	writeFile(t, root, ".runtime/observations/archive/mihomo-20261210T1500Z-a.jsonl", `{"received_at":"2026-12-10T15:00:00Z","timestamp":"2026-12-01T00:00:00Z","kind":"gap","message":"controller with spaces https://example.test/private-subscription?token=private-query 119.29.29.29:53 failed"}`+"\n")
	writeFile(t, platform, "takeover-status.json", `{"id":9007199254740993,"secret":"private-secret","nested":"{\"password\":\"private-password\"}","output":"Authorization: Bearer private-bearer","proxy":"ss://private-proxy@host:1234","address":"192.168.6.1:53"}`)
	files, m := exportFiles(t, Options{WorkDir: root, DiagnosticsDir: platform, Window: MaxWindow, Now: now})
	if !m.DeveloperRaw || !strings.Contains(files["logs/mihomo-controller.jsonl"], "119.29.29.29:53 failed") {
		t.Fatal("receipt clock was ignored or developer mode was misreported")
	}
	for name, data := range files {
		for _, secret := range []string{"controller with spaces", "private-subscription", "private-query", "private-secret", "private-password", "private-bearer", "private-proxy", "private-node"} {
			if strings.Contains(data, secret) {
				t.Fatalf("%s leaked %s", name, secret)
			}
		}
	}
	if !json.Valid([]byte(files["diagnostics/takeover-status.json"])) || !strings.Contains(files["diagnostics/takeover-status.json"], "192.168.6.1:53") {
		t.Fatal("sanitization damaged the diagnostic structure or address")
	}
	if !strings.Contains(files["diagnostics/config-network.json"], "119.29.29.29") || !strings.Contains(files["diagnostics/takeover-status.json"], "9007199254740993") {
		t.Fatal("DNS configuration or exact event identity was lost")
	}
}

func TestExportDoesNotBootstrapAndRejectsEscapingSources(t *testing.T) {
	root := filepath.Join(t.TempDir(), "uninitialized")
	now := time.Now()
	_, m := exportFiles(t, Options{WorkDir: root, Window: MaxWindow, Now: now})
	if _, err := os.Stat(root); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("export created runtime state")
	}
	if len(m.Sources) == 0 {
		t.Fatal("missing sources were silently ignored")
	}
	writeFile(t, root, ".runtime/logs/marker", "")
	secret := filepath.Join(t.TempDir(), "external-secret")
	if err := os.WriteFile(secret, []byte(now.Add(-time.Hour).Format(time.RFC3339)+" external-file-secret\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(root, ".runtime/logs/watchdog.jsonl")); err != nil {
		t.Fatal(err)
	}
	files, _ := exportFiles(t, Options{WorkDir: root, Window: MaxWindow, Now: now})
	for _, data := range files {
		if strings.Contains(data, "external-file-secret") {
			t.Fatal("export followed a log file symlink outside its source")
		}
	}
}

type brokenWriter struct{}

func (brokenWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestExportRejectsInvalidWindowsAndPropagatesTransferFailure(t *testing.T) {
	for _, window := range []time.Duration{0, -time.Second, MaxWindow + time.Nanosecond} {
		if err := Write(context.Background(), io.Discard, Options{Window: window}); err == nil {
			t.Fatalf("accepted window %s", window)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := Write(ctx, io.Discard, Options{WorkDir: t.TempDir(), Window: MaxWindow}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation not propagated: %v", err)
	}
	if err := Write(context.Background(), brokenWriter{}, Options{WorkDir: t.TempDir(), Window: MaxWindow}); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("output failure not propagated: %v", err)
	}
}
