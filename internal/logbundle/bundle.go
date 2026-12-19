// Package logbundle exports retained evidence. Export never changes retention,
// starts a collector, or changes the runtime or OpenWrt network state.
package logbundle

import (
	"archive/zip"
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"localclash/internal/smartobserve"

	"gopkg.in/yaml.v3"
)

const MaxWindow = 12 * time.Hour

type Options struct {
	WorkDir        string
	DiagnosticsDir string
	Window         time.Duration
	Now            time.Time
	Version        string
}

type Source struct {
	Name          string     `json:"name"`
	Available     bool       `json:"available"`
	Records       int        `json:"records"`
	FirstAt       *time.Time `json:"first_at,omitempty"`
	LastAt        *time.Time `json:"last_at,omitempty"`
	OutsideWindow int        `json:"outside_window"`
	UntimedLines  int        `json:"untimed_lines"`
	PartialLines  int        `json:"partial_lines"`
	Errors        []string   `json:"errors,omitempty"`
}

type Manifest struct {
	SchemaVersion    int       `json:"schema_version"`
	CoreVersion      string    `json:"core_version"`
	CollectedAt      time.Time `json:"collected_at"`
	Since            time.Time `json:"since"`
	Until            time.Time `json:"until"`
	MaxWindowSeconds int       `json:"max_window_seconds"`
	CoverageComplete bool      `json:"coverage_complete"`
	DeveloperRaw     bool      `json:"developer_raw"`
	Sources          []Source  `json:"sources"`
	Limitations      []string  `json:"limitations"`
}

type bundle struct {
	ctx context.Context
	zip *zip.Writer
	red redactor
	m   Manifest
}

func Write(ctx context.Context, output io.Writer, opts Options) error {
	if opts.Window <= 0 || opts.Window > MaxWindow {
		return errors.New("log export window must be positive and at most 12h")
	}
	if opts.Now.IsZero() {
		opts.Now = time.Now()
	}
	opts.Now = opts.Now.UTC()
	b := bundle{ctx: ctx, zip: zip.NewWriter(output), m: Manifest{
		SchemaVersion: 1, CoreVersion: opts.Version, CollectedAt: opts.Now,
		Since: opts.Now.Add(-opts.Window), Until: opts.Now, MaxWindowSeconds: int(MaxWindow.Seconds()),
		Sources: []Source{}, Limitations: []string{
			"仅导出指定时间范围内仍留存的数据；不会补回已清理、未采集或断线期间的日志。",
			"原始日志遵循现有开发者模式与容量策略；控制器日志流没有序号，不能保证连续完整覆盖。",
			"无可识别时间的日志行和未写完的末行会跳过；多行日志仅保留可确认时间范围内的部分。",
			"当前状态和网络快照采集于导出时；其中的进程启动时间等字段可能早于日志窗口。",
			"已遮蔽订阅链接路径、代理 URI 和常见认证凭据；地址、端口、域名与错误文本仍保留供排障。",
		},
	}}
	if err := b.networkConfig(filepath.Join(opts.WorkDir, ".runtime/mihomo")); err != nil {
		return err
	}
	observations := filepath.Join(opts.WorkDir, ".runtime/observations/smart")
	policy, policyErr := smartobserve.ReadStoragePolicy(observations)
	b.m.DeveloperRaw = policy.DeveloperRaw
	if !policy.DeveloperRaw {
		b.m.Limitations = append(b.m.Limitations, "未开启开发者日志时仅导出仍保留的历史数据。内存评分不生成历史记录，缺失数据不代表零流量。")
	}
	if policyErr != nil {
		b.m.Limitations = append(b.m.Limitations, "日志保存设置读取失败："+b.red.text(policyErr.Error()))
	}
	for _, spec := range []struct{ name, dir, pattern string }{
		{"logs/mihomo.log", ".runtime/mihomo", "mihomo.log"},
		{"logs/mihomo-daily.log", ".runtime/mihomo/logs", "mihomo-*.log"},
		{"logs/watchdog.jsonl", ".runtime/logs", "watchdog.jsonl*"},
		{"logs/tasks.jsonl", ".runtime/mcp-tasks", "*.log*"},
		{"logs/mihomo-controller.jsonl", ".runtime/observations/archive", "mihomo-*.jsonl"},
	} {
		if err := b.logs(spec.name, filepath.Join(opts.WorkDir, spec.dir), spec.pattern); err != nil {
			return err
		}
	}
	if err := b.observations(observations); err != nil {
		return err
	}
	if opts.DiagnosticsDir != "" {
		for _, spec := range []struct{ name, file string }{
			{"logs/helper.log", "helper.log"},
			{"logs/takeover-events.jsonl", "takeover-events.jsonl"},
			{"logs/system.log", "system.log"},
		} {
			if err := b.logs(spec.name, opts.DiagnosticsDir, spec.file); err != nil {
				return err
			}
		}
		for _, name := range []string{"collection.json", "takeover-status.json", "takeover-status.stderr", "network.txt", "network.stderr", "runtime-status.json", "runtime-status.stderr", "component-status.json", "component-status.stderr", "environment.txt", "system.stderr"} {
			if err := b.snapshot("diagnostics/"+name, opts.DiagnosticsDir, name); err != nil {
				return err
			}
		}
	}
	readme := fmt.Sprintf("localClash 日志与诊断\n\n日志范围：[ %s, %s )，最多 12 小时。\n这是仍留存的数据，不代表完整的 12 小时历史；缺失及各来源实际起止时间见 manifest.json。\n开发者原始日志模式：%t（导出不会更改此设置）。\n\nlogs/：按时间筛选的留存日志；system.log 时间统一为 UTC。\nobservations/：留存的 Smart 明细及整分钟摘要。\ndiagnostics/：导出时的运行状态、DNS 状态与可用的探测结果、接管状态和网络快照。\ncollection.json 记录 DNS 探测是否执行，以及未执行的原因；命令成功不代表 DNS 已通过。\n\n可直接将此 ZIP 发给维护者，无需建立 GitHub Issue。\n", b.m.Since.Format(time.RFC3339), b.m.Until.Format(time.RFC3339), b.m.DeveloperRaw)
	if err := b.bytes("README.txt", []byte(readme)); err != nil {
		return err
	}
	data, err := json.MarshalIndent(b.m, "", "  ")
	if err != nil {
		return err
	}
	if err := b.bytes("manifest.json", append(data, '\n')); err != nil {
		return err
	}
	return b.zip.Close()
}

func (b *bundle) entry(name string) (io.Writer, error) {
	if err := b.ctx.Err(); err != nil {
		return nil, err
	}
	h := &zip.FileHeader{Name: name, Method: zip.Deflate}
	h.SetModTime(b.m.CollectedAt)
	h.SetMode(0600)
	return b.zip.CreateHeader(h)
}

func (b *bundle) bytes(name string, data []byte) error {
	w, err := b.entry(name)
	if err != nil {
		return err
	}
	_, err = w.Write(data)
	return err
}

func (b *bundle) sourceError(s *Source, err error) {
	s.Errors = append(s.Errors, b.red.text(err.Error()))
}

func (b *bundle) networkConfig(dir string) error {
	s := Source{Name: "diagnostics/config-network.json"}
	defer func() { b.m.Sources = append(b.m.Sources, s) }()
	root, err := os.OpenRoot(dir)
	if err != nil {
		b.sourceError(&s, err)
		return nil
	}
	defer root.Close()
	file, err := root.Open("config.yaml")
	if err != nil {
		b.sourceError(&s, err)
		return nil
	}
	defer file.Close()
	// Select only network diagnostics. Never export proxy definitions,
	// subscriptions, the controller credential or the generated YAML itself.
	var config struct {
		Secret     string `yaml:"secret" json:"-"`
		DNS        any    `yaml:"dns" json:"dns,omitempty"`
		TUN        any    `yaml:"tun" json:"tun,omitempty"`
		IPv6       bool   `yaml:"ipv6" json:"ipv6"`
		Mode       string `yaml:"mode" json:"mode,omitempty"`
		LogLevel   string `yaml:"log-level" json:"log_level,omitempty"`
		Controller string `yaml:"external-controller" json:"external_controller,omitempty"`
	}
	if err := yaml.NewDecoder(file).Decode(&config); err != nil {
		b.sourceError(&s, err)
		return nil
	}
	b.red.secret = config.Secret
	data, err := json.Marshal(config)
	if err != nil {
		b.sourceError(&s, err)
		return nil
	}
	s.Available = true
	return b.bytes(s.Name, []byte(b.red.line(string(data))))
}

func (b *bundle) record(s *Source, at time.Time) {
	s.Records++
	if s.FirstAt == nil || at.Before(*s.FirstAt) {
		copy := at
		s.FirstAt = &copy
	}
	if s.LastAt == nil || at.After(*s.LastAt) {
		copy := at
		s.LastAt = &copy
	}
}

func (b *bundle) logs(name, dir, pattern string) error {
	s := Source{Name: name}
	defer func() { b.m.Sources = append(b.m.Sources, s) }()
	root, err := os.OpenRoot(dir)
	if err != nil {
		b.sourceError(&s, err)
		return nil
	}
	defer root.Close()
	paths, err := fs.Glob(root.FS(), pattern)
	if err != nil {
		b.sourceError(&s, err)
		return nil
	}
	if len(paths) == 0 {
		b.sourceError(&s, errors.New("no retained source files"))
		return nil
	}
	w, err := b.entry(name)
	if err != nil {
		return err
	}
	location := time.Local
	if name == "logs/system.log" {
		location = time.UTC
	}
	for _, path := range paths {
		if err := b.ctx.Err(); err != nil {
			return err
		}
		info, err := root.Lstat(path)
		if err != nil || !info.Mode().IsRegular() {
			b.sourceError(&s, fmt.Errorf("%s is not a readable regular file", path))
			continue
		}
		file, err := root.Open(path)
		if err != nil {
			b.sourceError(&s, err)
			continue
		}
		info, err = file.Stat()
		if err == nil && !info.Mode().IsRegular() {
			err = errors.New("source is not a regular file")
		}
		if err != nil {
			file.Close()
			b.sourceError(&s, err)
			continue
		}
		s.Available = true
		// Freeze the size, not the writer. Do not hold retention or database
		// locks while a browser consumes a slow streaming download.
		reader := bufio.NewReader(io.LimitReader(file, info.Size()))
		for {
			if err := b.ctx.Err(); err != nil {
				file.Close()
				return err
			}
			line, readErr := reader.ReadString('\n')
			if len(line) > 0 {
				if !strings.HasSuffix(line, "\n") {
					s.PartialLines++
				} else if at, ok := lineTime(line, location); !ok {
					s.UntimedLines++
				} else if at.Before(b.m.Since) || !at.Before(b.m.Until) {
					s.OutsideWindow++
				} else {
					if _, err := io.WriteString(w, b.red.line(strings.TrimRight(line, "\r\n"))+"\n"); err != nil {
						file.Close()
						return err
					}
					b.record(&s, at)
				}
			}
			if readErr != nil {
				if !errors.Is(readErr, io.EOF) {
					b.sourceError(&s, readErr)
				}
				break
			}
		}
		file.Close()
	}
	return nil
}

func (b *bundle) snapshot(name, dir, file string) error {
	s := Source{Name: name}
	defer func() { b.m.Sources = append(b.m.Sources, s) }()
	root, err := os.OpenRoot(dir)
	if err != nil {
		b.sourceError(&s, err)
		return nil
	}
	defer root.Close()
	if info, err := root.Lstat(file); err != nil || !info.Mode().IsRegular() {
		b.sourceError(&s, errors.New("snapshot is not a readable regular file"))
		return nil
	}
	f, err := root.Open(file)
	if err != nil {
		b.sourceError(&s, err)
		return nil
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		b.sourceError(&s, errors.New("snapshot is not a readable regular file"))
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(f, info.Size()))
	if err != nil {
		b.sourceError(&s, err)
		return nil
	}
	s.Available = true
	return b.bytes(name, []byte(b.red.line(string(data))))
}

func (b *bundle) observations(dir string) error {
	events, summaries, readErr := smartobserve.RetainedEvidence(dir, b.m.Since, b.m.Until)
	for _, spec := range []struct {
		name string
		rows int
	}{{"observations/details.jsonl", len(events)}, {"observations/minutes.jsonl", len(summaries)}} {
		s := Source{Name: spec.name, Available: readErr == nil}
		if readErr != nil {
			b.sourceError(&s, readErr)
		}
		w, err := b.entry(spec.name)
		if err != nil {
			return err
		}
		for i := 0; i < spec.rows; i++ {
			var value any
			var at time.Time
			if spec.name == "observations/details.jsonl" {
				value, at = events[i], events[i].At
			} else {
				value, at = summaries[i], summaries[i].Minute
			}
			data, err := json.Marshal(value)
			if err != nil {
				return err
			}
			if _, err := io.WriteString(w, b.red.line(string(data))+"\n"); err != nil {
				return err
			}
			b.record(&s, at)
		}
		b.m.Sources = append(b.m.Sources, s)
	}
	return nil
}

var mihomoTime = regexp.MustCompile(`\btime="?([^"\s]+)`)

func lineTime(line string, location *time.Location) (time.Time, bool) {
	var fields map[string]json.RawMessage
	if json.Unmarshal([]byte(line), &fields) == nil {
		for _, key := range []string{"received_at", "ts", "timestamp", "at"} {
			var value string
			if json.Unmarshal(fields[key], &value) == nil {
				if at, err := time.Parse(time.RFC3339Nano, value); err == nil {
					return at, true
				}
			}
		}
		return time.Time{}, false
	}
	if match := mihomoTime.FindStringSubmatch(line); len(match) > 1 {
		if at, err := time.Parse(time.RFC3339Nano, match[1]); err == nil {
			return at, true
		}
	}
	if prefix, _, ok := strings.Cut(line, " "); ok {
		if at, err := time.Parse(time.RFC3339Nano, strings.Trim(prefix, "[]")); err == nil {
			return at, true
		}
	}
	// LuCI captures OpenWrt logread in UTC because its text has no UTC offset.
	if len(line) >= 24 {
		if at, err := time.ParseInLocation("Mon Jan _2 15:04:05 2006", line[:24], location); err == nil {
			return at, true
		}
	}
	return time.Time{}, false
}
