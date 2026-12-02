package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata"

	"localclash/internal/capability"
	"localclash/internal/chatgptavailable"
	"localclash/internal/poolcontract"
	"localclash/internal/poolprepare"
	"localclash/internal/runtimesupervision"

	"gopkg.in/yaml.v3"
)

const defaultPeriod = "15m"

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := run(ctx, os.Args[1:]); err != nil && !errors.Is(err, context.Canceled) {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errors.New("usage: localclash-pools prepare|refresh|schedule|features")
	}
	flags := flag.NewFlagSet(args[0], flag.ContinueOnError)
	switch args[0] {
	case "features":
		if len(args) != 1 {
			return errors.New("usage: localclash-pools features")
		}
		return json.NewEncoder(os.Stdout).Encode(struct {
			SMTPPool                 bool `json:"smtp_pool"`
			YouTubeBulk              bool `json:"youtube_bulk"`
			EnhancedFilter           bool `json:"enhanced_filter"`
			EnhancedChatGPTStreaming bool `json:"enhanced_chatgpt_streaming"`
		}{SMTPPool: true, YouTubeBulk: true, EnhancedFilter: true, EnhancedChatGPTStreaming: true})
	case "prepare":
		core := flags.String("core", "", "Mihomo executable")
		workDir := flags.String("runtime", "", "Mihomo runtime directory")
		poolIDs := flags.String("pools", "", "comma-separated capability IDs")
		if err := flags.Parse(args[1:]); err != nil {
			return err
		}
		if *core == "" || !filepath.IsAbs(*workDir) || *poolIDs == "" || flags.NArg() != 0 {
			return errors.New("prepare requires --core, --runtime and --pools")
		}
		var input poolcontract.Input
		if err := yaml.NewDecoder(os.Stdin).Decode(&input); err != nil {
			return fmt.Errorf("read pool input: %w", err)
		}
		canonical, err := poolcontract.NewInput(input.Proxies)
		if err != nil {
			return err
		}
		if input.Version != canonical.Version || input.Revision != canonical.Revision {
			return errors.New("pool input version or revision mismatch")
		}
		var pools []poolcontract.Pool
		for _, id := range strings.Split(*poolIDs, ",") {
			pool, ok := poolcontract.Lookup(id)
			if !ok {
				return fmt.Errorf("unsupported pool %q", id)
			}
			pools = append(pools, pool)
		}
		results, err := poolprepare.Prepare(ctx, input, pools, poolprepare.Options{
			CorePath: *core, RuntimeDir: *workDir,
		})
		if err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(results)
	case "refresh", "schedule":
		workDir := flags.String("runtime", "", "Mihomo runtime directory")
		period := flags.String("period", defaultPeriod, "5m, 15m, 30m, 1h or daily-08")
		enhancedFilter := flags.Bool("enhanced-filter", false, "require additional connectivity for the automatic pool and a supported Statsig country and complete SSE and WebSocket streams for the ChatGPT pool")
		if err := flags.Parse(args[1:]); err != nil {
			return err
		}
		if !filepath.IsAbs(*workDir) || flags.NArg() != 0 {
			return errors.New("an absolute --runtime directory is required")
		}
		if args[0] == "schedule" {
			return schedule(ctx, *workDir, *period, *enhancedFilter)
		}
		results, err := refresh(ctx, *workDir, *enhancedFilter, time.Time{})
		return errors.Join(json.NewEncoder(os.Stdout).Encode(results), err)
	default:
		return fmt.Errorf("unknown localclash-pools command %q", args[0])
	}
}

func rebuild(ctx context.Context, input poolcontract.Input, pools []poolcontract.Pool, live *activeRuntime, config []byte, enhancedFilter bool, since time.Time) ([]capability.Result, error) {
	workDir := live.workDir
	parent := filepath.Join(workDir, poolcontract.Directory)
	var results []capability.Result
	err := runtimesupervision.WithLock(parent, func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		stage, err := os.MkdirTemp(filepath.Dir(workDir), ".pool-probe-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(stage)
		opts := poolprepare.Options{CorePath: live.state.LauncherPath, RuntimeDir: workDir, ProbeDir: stage, EnhancedFilter: enhancedFilter}
		opts.ChatGPTRound = chatgptavailable.NewProbeRound()
		var failures error
		for _, pool := range pools {
			if pool.Capability == poolcontract.BulkCapability && !enhancedFilter {
				continue
			}
			path := filepath.Join(workDir, pool.Path(input.Revision))
			if enhancedFilter && pool.Capability == poolcontract.AutoCapability {
				var err error
				opts.VideoDegraded, err = live.videoDegradations(ctx, config, pool, since)
				if err != nil {
					failures = errors.Join(failures, fmt.Errorf("%s: %w", pool.Provider, err))
					continue
				}
			}
			result, err := poolprepare.Qualify(ctx, pool, input, opts)
			if err == nil && result.ShouldPublish() {
				err = publish(ctx, live, pool, path, input, result)
				result.SnapshotPath = path
			}
			if err != nil {
				failures = errors.Join(failures, fmt.Errorf("%s: %w", pool.Provider, err))
				continue
			}
			results = append(results, result)
		}
		return failures
	})
	return results, err
}

func nextRun(now time.Time, period string) (time.Time, error) {
	switch period {
	case "5m", "15m", "30m", "1h":
		interval, _ := time.ParseDuration(period)
		return now.Add(interval), nil
	case "daily-08":
		today := time.Date(now.Year(), now.Month(), now.Day(), 8, 0, 0, 0, now.Location())
		if !today.After(now) {
			today = time.Date(now.Year(), now.Month(), now.Day()+1, 8, 0, 0, 0, now.Location())
		}
		return today, nil
	default:
		return time.Time{}, fmt.Errorf("invalid pool update period %q", period)
	}
}

type scheduleStatus struct {
	Pending                  []string                         `json:"pending,omitempty"`
	Refreshing               bool                             `json:"refreshing,omitempty"`
	StartedAt                *time.Time                       `json:"started_at,omitempty"`
	BulkQualificationVersion int                              `json:"youtube_qualification_version,omitempty"`
	BulkQuality              *capability.BulkQuality          `json:"youtube_bulk,omitempty"`
	EnhancedFilter           bool                             `json:"enhanced_filter"`
	AutoQuality              *capability.AutoQuality          `json:"auto_quality,omitempty"`
	SMTPQuality              *capability.SMTPQuality          `json:"smtp_quality,omitempty"`
	ChatGPTStreaming         *capability.EnhancedProbeSummary `json:"chatgpt_streaming,omitempty"`
	ChatGPTPools             map[string]chatGPTPoolStatus     `json:"chatgpt_pools,omitempty"`
	DurationMS               int64                            `json:"duration_ms,omitempty"`
	NextRunAt                *time.Time                       `json:"next_run_at,omitempty"`
	LastRunAt                *time.Time                       `json:"last_run_at,omitempty"`
	LastAutoProbeAt          *time.Time                       `json:"last_auto_probe_at,omitempty"`
	// A startup catch-up preserves completed results for unaffected profiles.
	Qualified  map[string]int                           `json:"qualified,omitempty"`
	Selections map[string]*capability.SelectionDecision `json:"selections,omitempty"`
	Error      string                                   `json:"error,omitempty"`
	// Counts include completed probe results even when publication was skipped.
	ChatGPTDiscardedEmpty bool `json:"chatgpt_discarded_empty,omitempty"`
}

type chatGPTPoolStatus struct {
	QualifiedCount   int                              `json:"qualified_count"`
	ReusedProbeCount int                              `json:"reused_probe_count"`
	GeoIPOrder       *capability.GeoIPOrder           `json:"geoip_order,omitempty"`
	Streaming        *capability.EnhancedProbeSummary `json:"streaming,omitempty"`
	DiscardedEmpty   bool                             `json:"discarded_empty,omitempty"`
}

func schedule(ctx context.Context, workDir, period string, enhancedFilter bool) error {
	due, err := nextRun(time.Now(), period)
	if err != nil {
		return err
	}
	dir := filepath.Join(workDir, poolcontract.Directory)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	statusPath := filepath.Join(dir, "schedule.json")
	var status scheduleStatus
	if data, err := os.ReadFile(statusPath); err == nil {
		if err := json.Unmarshal(data, &status); err != nil {
			fmt.Fprintln(os.Stderr, "decode previous pool schedule status:", err)
			status = scheduleStatus{}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	startupProfiles, err := startupPendingPools(workDir, enhancedFilter)
	if err != nil {
		return err
	}
	status.Pending = slices.Clone(startupProfiles)
	bulk, _ := poolcontract.Lookup(poolcontract.BulkCapability)
	if status.BulkQualificationVersion != bulk.QualificationVersion || slices.Contains(startupProfiles, poolcontract.BulkCapability) {
		status.BulkQuality = nil
		delete(status.Qualified, poolcontract.BulkCapability)
		delete(status.Selections, poolcontract.BulkCapability)
	}
	status.Refreshing, status.StartedAt = false, nil
	if len(startupProfiles) > 0 {
		due = time.Now()
	}
	for {
		status.EnhancedFilter = enhancedFilter
		status.NextRunAt = &due
		if err := writeScheduleStatus(statusPath, status); err != nil {
			return err
		}
		timer := time.NewTimer(time.Until(due))
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		status.NextRunAt = nil
		started := time.Now()
		status.Refreshing, status.StartedAt = true, &started
		if err := writeScheduleStatus(statusPath, status); err != nil {
			return err
		}
		var since time.Time
		if status.LastAutoProbeAt != nil {
			since = *status.LastAutoProbeAt
		} else if status.LastRunAt != nil {
			since = *status.LastRunAt
		}
		partial := len(startupProfiles) > 0
		results, err := refreshProfiles(ctx, workDir, enhancedFilter, since, startupProfiles)
		startupProfiles = nil
		if ctx.Err() != nil {
			return ctx.Err()
		}
		finished := time.Now()
		status.Refreshing = false
		status.DurationMS = finished.Sub(started).Milliseconds()
		if !partial {
			status.BulkQuality = nil
			status.AutoQuality = nil
			status.SMTPQuality = nil
			status.ChatGPTStreaming = nil
			status.ChatGPTPools = make(map[string]chatGPTPoolStatus)
			status.ChatGPTDiscardedEmpty = false
			status.Qualified = make(map[string]int, len(results))
			status.Selections = make(map[string]*capability.SelectionDecision, len(results))
		}
		status.LastRunAt = &finished
		status.Error = ""
		if err != nil {
			status.Error = err.Error()
			fmt.Fprintln(os.Stderr, "refresh qualified pools:", err)
		}
		if status.Qualified == nil {
			status.Qualified = make(map[string]int)
		}
		if status.Selections == nil {
			status.Selections = make(map[string]*capability.SelectionDecision)
		}
		for _, result := range results {
			if result.ShouldPublish() {
				status.Pending = slices.DeleteFunc(status.Pending, func(profile string) bool { return profile == result.Profile })
			}
			status.Qualified[result.Profile] = result.QualifiedCount
			if poolcontract.IsChatGPT(result.Profile) {
				status.ChatGPTPools[result.Profile] = chatGPTPoolStatus{QualifiedCount: result.QualifiedCount,
					ReusedProbeCount: result.ReusedProbeCount, GeoIPOrder: result.GeoIPOrder,
					Streaming: result.ChatGPTStreaming, DiscardedEmpty: result.DiscardedEmpty}
				status.ChatGPTDiscardedEmpty = status.ChatGPTDiscardedEmpty || result.DiscardedEmpty
			}
			if result.Selection != nil {
				status.Selections[result.Profile] = result.Selection
			}
			switch result.Profile {
			case poolcontract.BulkCapability:
				status.BulkQuality = result.BulkQuality
				status.BulkQualificationVersion = bulk.QualificationVersion
			case poolcontract.AutoCapability:
				status.AutoQuality = result.AutoQuality
				if enhancedFilter && result.AutoQuality != nil && result.AutoQuality.VideoDegradedSkipped != nil {
					status.LastAutoProbeAt = &started
				}
			case poolcontract.ChatGPTCapability:
				status.ChatGPTStreaming = result.ChatGPTStreaming
			case poolcontract.SMTPCapability:
				status.SMTPQuality = result.SMTPQuality
			}
		}
		due, _ = nextRun(due, period)
		for !due.After(finished) {
			due, _ = nextRun(due, period)
		}
	}
}

func writeScheduleStatus(path string, status scheduleStatus) error {
	data, err := json.Marshal(status)
	if err != nil {
		return err
	}
	return poolcontract.WriteFile(path, data)
}
