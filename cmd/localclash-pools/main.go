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
	"strings"
	"syscall"
	"time"
	_ "time/tzdata"

	"localclash/internal/capability"
	"localclash/internal/poolcontract"
	"localclash/internal/poolprepare"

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
		return errors.New("usage: localclash-pools prepare|refresh|schedule|features|sample-automatic|shadow-run|shadow-report")
	}
	flags := flag.NewFlagSet(args[0], flag.ContinueOnError)
	switch args[0] {
	case "shadow-run", "shadow-report":
		return shadowCommand(ctx, flags, args[1:])
	case "sample-automatic":
		workDir := flags.String("runtime", "", "active Mihomo runtime directory")
		if err := flags.Parse(args[1:]); err != nil {
			return err
		}
		if !filepath.IsAbs(*workDir) || flags.NArg() != 0 {
			return errors.New("sample-automatic requires an absolute --runtime directory")
		}
		live, config, err := readActiveRuntime(*workDir)
		if err != nil {
			return err
		}
		defer live.client.HTTPClient.CloseIdleConnections()
		input, err := poolcontract.AutomaticInput(config)
		if err != nil {
			return err
		}
		if input.Revision == "" {
			return errors.New("no active Smart automatic provider")
		}
		history, err := readCFHistory(*workDir)
		if err != nil {
			return err
		}
		sample, err := poolprepare.SampleAutomaticWithBlacklist(ctx, input, live.client, history.blocked(), history.UpdatedAt)
		if err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(sample)
	case "features":
		if len(args) != 1 {
			return errors.New("usage: localclash-pools features")
		}
		return json.NewEncoder(os.Stdout).Encode(struct {
			SMTPPool                  bool `json:"smtp_pool"`
			YouTubeBulk               bool `json:"youtube_bulk"`
			EnhancedFilter            bool `json:"enhanced_filter"`
			EnhancedChatGPTStreaming  bool `json:"enhanced_chatgpt_streaming"`
			AutomaticPool             bool `json:"automatic_pool"`
			SmartAutomaticPool        bool `json:"smart_auto_pool"`
			DefaultTestSeconds        int  `json:"default_test_seconds"`
			CommunicationTestProtocol int  `json:"communication_test_protocol"`
			HistoryRetest             bool `json:"history_retest"`
		}{SmartAutomaticPool: true, DefaultTestSeconds: int(poolprepare.DefaultTestDuration / time.Second), SMTPPool: true, EnhancedFilter: true, EnhancedChatGPTStreaming: true, CommunicationTestProtocol: poolprepare.ProtocolVersion, HistoryRetest: true})
	case "prepare":
		budget := testBudgetFlags(flags)
		core := flags.String("core", "", "Mihomo executable")
		workDir := flags.String("runtime", "", "Mihomo runtime directory")
		poolIDs := flags.String("pools", "", "comma-separated capability IDs")
		if err := flags.Parse(args[1:]); err != nil {
			return err
		}
		selectedBudget, err := budget()
		if err != nil {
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
			CorePath: *core, RuntimeDir: *workDir, Budget: selectedBudget,
		})
		if err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(results)
	case "refresh", "schedule":
		budget := testBudgetFlags(flags)
		workDir := flags.String("runtime", "", "Mihomo runtime directory")
		period := flags.String("period", defaultPeriod, "5m, 15m, 30m, 1h or daily-08")
		enhancedFilter := flags.Bool("enhanced-filter", false, "require a supported Statsig country and complete SSE and WebSocket streams for ChatGPT")
		if err := flags.Parse(args[1:]); err != nil {
			return err
		}
		selectedBudget, err := budget()
		if err != nil {
			return err
		}
		if !filepath.IsAbs(*workDir) || flags.NArg() != 0 {
			return errors.New("an absolute --runtime directory is required")
		}
		if args[0] == "schedule" {
			return schedule(ctx, *workDir, *period, *enhancedFilter, selectedBudget)
		}
		_, autoErr := refreshAutomatic(ctx, *workDir)
		if errors.Is(autoErr, poolprepare.ErrNoHealthHistory) {
			autoErr = nil
		}
		results, err := refresh(ctx, *workDir, *enhancedFilter, selectedBudget)
		return errors.Join(json.NewEncoder(os.Stdout).Encode(results), err, autoErr)
	default:
		return fmt.Errorf("unknown localclash-pools command %q", args[0])
	}
}

func rebuild(ctx context.Context, input poolcontract.Input, pools []poolcontract.Pool, live *activeRuntime, config []byte, enhancedFilter bool, budgets ...poolprepare.Budget) ([]capability.Result, error) {
	opts := poolprepare.Options{
		CorePath: live.state.LauncherPath, RuntimeDir: live.workDir,
		EnhancedFilter: enhancedFilter, Reader: live.client,
		Live: &poolprepare.LiveProviders{
			WeightGroups: weightGroups(config),
			Publish: func(pool poolcontract.Pool, path string, result capability.Result) error {
				return publish(ctx, live, pool, path, input, result)
			},
		},
	}
	if len(budgets) > 0 {
		opts.Budget = budgets[0]
	}
	return poolprepare.Prepare(ctx, input, pools, opts)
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
	CommunicationTests map[string]json.RawMessage               `json:"communication_tests,omitempty"`
	Refreshing         bool                                     `json:"refreshing,omitempty"`
	StartedAt          *time.Time                               `json:"started_at,omitempty"`
	EnhancedFilter     bool                                     `json:"enhanced_filter"`
	SMTPQuality        *capability.SMTPQuality                  `json:"smtp_quality,omitempty"`
	ChatGPTStreaming   *capability.EnhancedProbeSummary         `json:"chatgpt_streaming,omitempty"`
	ChatGPTPools       map[string]chatGPTPoolStatus             `json:"chatgpt_pools,omitempty"`
	DurationMS         int64                                    `json:"duration_ms,omitempty"`
	NextRunAt          *time.Time                               `json:"next_run_at,omitempty"`
	LastRunAt          *time.Time                               `json:"last_run_at,omitempty"`
	Qualified          map[string]int                           `json:"qualified,omitempty"`
	Selections         map[string]*capability.SelectionDecision `json:"selections,omitempty"`
	Error              string                                   `json:"error,omitempty"`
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

func schedule(ctx context.Context, workDir, period string, enhancedFilter bool, budgets ...poolprepare.Budget) error {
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
	for profile := range status.Qualified {
		if _, supported := poolcontract.Lookup(profile); !supported {
			delete(status.Qualified, profile)
		}
	}
	for profile := range status.Selections {
		if _, supported := poolcontract.Lookup(profile); !supported {
			delete(status.Selections, profile)
		}
	}
	status.Refreshing, status.StartedAt = false, nil
	autoCtx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		scheduleAutomatic(autoCtx, workDir)
	}()
	defer func() { stop(); <-done }()
	for {
		status.EnhancedFilter = enhancedFilter
		status.NextRunAt = &due
		if err := writePoolJSON(statusPath, status); err != nil {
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
		if err := writePoolJSON(statusPath, status); err != nil {
			return err
		}
		var budget poolprepare.Budget
		if len(budgets) > 0 {
			budget = budgets[0]
		}
		cfDone := make(chan error, 1)
		go func() { cfDone <- testAutomaticCF(ctx, workDir, budget) }()
		results, err := refresh(ctx, workDir, enhancedFilter, budgets...)
		err = errors.Join(err, <-cfDone)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		finished := time.Now()
		status.Refreshing = false
		status.DurationMS = finished.Sub(started).Milliseconds()
		status.SMTPQuality = nil
		status.ChatGPTStreaming = nil
		status.ChatGPTPools = make(map[string]chatGPTPoolStatus)
		status.ChatGPTDiscardedEmpty = false
		status.Qualified = make(map[string]int, len(results))
		status.CommunicationTests = make(map[string]json.RawMessage, len(results))
		status.Selections = make(map[string]*capability.SelectionDecision, len(results))
		status.LastRunAt = &finished
		status.Error = ""
		if err != nil {
			status.Error = err.Error()
			fmt.Fprintln(os.Stderr, "refresh qualified pools:", err)
		}
		for _, result := range results {
			if len(result.CommunicationTest) > 0 {
				status.CommunicationTests[result.Profile] = result.CommunicationTest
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

func writePoolJSON(path string, status any) error {
	data, err := json.Marshal(status)
	if err != nil {
		return err
	}
	return poolcontract.WriteFile(path, data)
}
