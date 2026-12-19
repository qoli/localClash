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

	"localclash/internal/logarchive"
	"localclash/internal/logbundle"
	"localclash/internal/smartobserve"
	"localclash/internal/workspace"
)

func runLogs(args []string) error {
	if len(args) == 0 {
		return errors.New("logs requires collect, export, storage, observe, observations, rewards, replay-rewards, replay-quality, replay-fallbacks, replay-pools, reward-policy or import-report")
	}
	if args[0] == "export" {
		return runLogExport(args[1:])
	}
	if args[0] == "collect" {
		return runLogCollector(args[1:])
	}
	if args[0] == "reward-policy" {
		return runRewardPolicy(args[1:])
	}
	if args[0] == "storage" {
		return runLogStorage(args[1:])
	}
	fs := flag.NewFlagSet("logs "+args[0], flag.ContinueOnError)
	dir := fs.String("output-dir", logDefaultPath(".runtime/observations/smart"), "persistent Smart observation directory")
	_ = fs.Bool("json", true, "print JSON")
	switch args[0] {
	case "replay-pools":
		archive := fs.String("archive-dir", "", "read-only offline developer archive copy")
		samples := fs.String("samples", "", "chronological sample-automatic JSONL")
		lag := fs.Duration("health-lag", time.Second, "health cutoff before publication")
		margin := fs.Duration("margin", 3*time.Second, "guard time around provider changes")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if fs.NArg() != 0 || *archive == "" || *samples == "" {
			return errors.New("logs replay-pools requires --archive-dir and --samples")
		}
		result, err := smartobserve.ReplayPools(*archive, *samples, *lag, *margin)
		if err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(result)
	case "replay-fallbacks":
		archive := fs.String("archive-dir", "", "read-only offline archive copy")
		since := fs.String("since", "", "inclusive receipt time RFC3339")
		until := fs.String("until", "", "exclusive receipt time RFC3339")
		events := fs.Bool("events", false, "include correlated stages")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if fs.NArg() != 0 || *archive == "" || *since == "" || *until == "" {
			return errors.New("logs replay-fallbacks requires --archive-dir, --since and --until")
		}
		start, err := time.Parse(time.RFC3339Nano, *since)
		if err != nil {
			return err
		}
		end, err := time.Parse(time.RFC3339Nano, *until)
		if err != nil {
			return err
		}
		result, err := smartobserve.ReplayFallbacks(*archive, start, end, *events)
		if err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(result)
	case "replay-quality":
		archive := fs.String("archive-dir", "", "read-only offline archive copy")
		inputs := fs.String("inputs-dir", "", "read-only host-roles.json, delivery-demands.json, response-evidence.json and services.json directory")
		since := fs.String("since", "", "inclusive receipt-clock replay start RFC3339")
		until := fs.String("until", "", "exclusive input end RFC3339 (also the final shadow evaluation clock)")
		frames := fs.Bool("events", false, "include each shadow evaluation frame and change reasons")
		source := fs.String("source-ip", "", "exact observed source IP")
		service := fs.String("service", "", "exact service")
		network := fs.String("network", "", "exact network")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if fs.NArg() != 0 || *archive == "" || *since == "" || *until == "" {
			return errors.New("logs replay-quality requires --archive-dir, --since and --until")
		}
		start, err := time.Parse(time.RFC3339Nano, *since)
		if err != nil {
			return err
		}
		end, err := time.Parse(time.RFC3339Nano, *until)
		if err != nil {
			return err
		}
		if *inputs == "" {
			*inputs = *dir
		}
		result, err := smartobserve.ReplayQuality(*archive, *inputs, smartobserve.ShadowReplayOptions{Since: start, Until: end, IncludeFrames: *frames, Filter: smartobserve.Filter{SourceIP: *source, Service: *service, Network: *network}})
		if err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(result)
	case "replay-rewards":
		archive := fs.String("archive-dir", "", "offline archive copy containing mihomo-*.jsonl")
		since := fs.String("since", "", "inclusive replay clock RFC3339")
		until := fs.String("until", "", "exclusive replay clock RFC3339")
		reconstruct := fs.Bool("reconstruct", false, "explicitly reconstruct receipt-clock snapshots when historical decision evidence is unavailable")
		coverage := fs.Bool("compare-coverage", false, "compare known and unclassified bandwidth evidence at recorded apply clocks")
		rows := fs.Bool("events", false, "include each complete decision and its comparisons")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if fs.NArg() != 0 || *archive == "" {
			return errors.New("logs replay-rewards requires --archive-dir PATH")
		}
		options := smartobserve.ReplayOptions{Reconstruct: *reconstruct, IncludeRows: *rows, CompareCoverage: *coverage}
		for _, v := range []struct {
			raw string
			at  *time.Time
		}{{*since, &options.Since}, {*until, &options.Until}} {
			if v.raw != "" {
				at, err := time.Parse(time.RFC3339Nano, v.raw)
				if err != nil {
					return err
				}
				*v.at = at
			}
		}
		if !options.Until.IsZero() && !options.Since.IsZero() && !options.Until.After(options.Since) {
			return errors.New("until must be after since")
		}
		result, err := smartobserve.ReplayRewards(*archive, *dir, options)
		if err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(result)
	case "observe":
		archive := fs.String("archive-dir", logDefaultPath(".runtime/observations/archive"), "read-only Mihomo log archive")
		interval := fs.Duration("interval", logarchive.SweepInterval, "archive polling interval")
		once := fs.Bool("once", false, "consume the currently available archive once")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if fs.NArg() != 0 {
			return errors.New("logs observe does not accept positional arguments")
		}
		if *once {
			n, err := smartobserve.Collect(*dir, *archive, time.Now())
			if err != nil {
				return err
			}
			return json.NewEncoder(os.Stdout).Encode(map[string]any{"added": n, "output_dir": *dir})
		}
		ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer cancel()
		return smartobserve.Run(ctx, *dir, *archive, *interval)
	case "import-report":
		input := fs.String("input", "", "complete masked diagnostic report")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if fs.NArg() != 0 || *input == "" {
			return errors.New("logs import-report requires --input PATH")
		}
		n, err := smartobserve.ImportReport(*dir, *input)
		if err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(map[string]any{"added": n, "output_dir": *dir})
	case "rewards":
		offline := fs.Bool("offline", false, "read retained observations rather than the running collector")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if fs.NArg() != 0 {
			return errors.New("logs rewards does not accept positional arguments")
		}
		var result smartobserve.AdviceResult
		var err error
		if *offline {
			result, err = new(smartobserve.AdviceEngine).Update(*dir, time.Now())
		} else {
			err = readCollector(*dir, "rewards", &result)
		}
		if err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(result)
	case "observations":
		since := fs.String("since", "", "inclusive RFC3339 occurrence time")
		until := fs.String("until", "", "exclusive RFC3339 occurrence time")
		group := fs.String("group", "", "exact group")
		node := fs.String("node", "", "exact node name")
		target := fs.String("target", "", "exact target or destination")
		network := fs.String("network", "", "network, for example udp")
		version := fs.String("core-version", "", "exact Mihomo core version")
		sourceIP := fs.String("source-ip", "", "source IP visible to the router")
		service := fs.String("service", "", "exact observed service domain or configured name")
		rewardHalfLife := fs.Duration("reward-half-life", smartobserve.DefaultRewardHalfLife, "advisory bandwidth reward freshness half-life (does not apply Smart weights)")
		events := fs.Bool("events", false, "include individual observations")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if fs.NArg() != 0 {
			return errors.New("logs observations does not accept positional arguments")
		}
		if *rewardHalfLife <= 0 {
			return errors.New("reward half-life must be positive")
		}
		filter := smartobserve.Filter{Group: *group, Node: *node, Target: *target, Network: *network, CoreVersion: *version, SourceIP: *sourceIP, Service: *service, RewardHalfLife: *rewardHalfLife, IncludeEvents: *events}
		for _, value := range []struct {
			input string
			dst   *time.Time
		}{{*since, &filter.Since}, {*until, &filter.Until}} {
			if value.input != "" {
				at, err := time.Parse(time.RFC3339Nano, value.input)
				if err != nil {
					return err
				}
				*value.dst = at
			}
		}
		if !filter.Since.IsZero() && !filter.Until.IsZero() && !filter.Until.After(filter.Since) {
			return errors.New("until must be after since")
		}
		result, err := smartobserve.Query(*dir, filter, time.Now())
		if err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(result)
	default:
		return fmt.Errorf("unknown logs command %q", args[0])
	}
}

func runLogExport(args []string) error {
	fs := flag.NewFlagSet("logs export", flag.ContinueOnError)
	window := fs.Duration("window", logbundle.MaxWindow, "retained log window, at most 12h")
	platform := fs.String("diagnostics-dir", "", "LuCI-collected platform diagnostics directory")
	check := fs.Bool("check", false, "report ZIP export capability without reading runtime data")
	_ = fs.Bool("json", true, "print capability as JSON (export itself is ZIP)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("logs export does not accept positional arguments")
	}
	if *window <= 0 || *window > logbundle.MaxWindow {
		return errors.New("log export window must be positive and at most 12h")
	}
	if *check {
		return json.NewEncoder(os.Stdout).Encode(map[string]any{"schema_version": 1, "format": "zip", "max_window_seconds": int(logbundle.MaxWindow.Seconds())})
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	return logbundle.Write(ctx, os.Stdout, logbundle.Options{WorkDir: logDefaultPath("."), DiagnosticsDir: *platform, Window: *window, Now: time.Now(), Version: version})
}

func runLogCollector(args []string) error {
	fs := flag.NewFlagSet("logs collect", flag.ContinueOnError)
	config := fs.String("config", logDefaultPath(".runtime/mihomo/config.yaml"), "read-only Mihomo config for controller address and secret")
	dir := fs.String("output-dir", logDefaultPath(".runtime/observations/archive"), "developer diagnostics archive")
	observations := fs.String("observations-dir", "", "persistent Smart observations (default next to the config runtime directory)")
	interval := fs.Duration("observe-interval", logarchive.SweepInterval, "Smart observation polling interval")
	externalRewards := fs.String("external-rewards", "apply", "external reward publication: apply, observe or off")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("logs collect does not accept positional arguments")
	}
	if *externalRewards != "apply" && *externalRewards != "observe" && *externalRewards != "off" {
		return errors.New("external rewards supports apply, observe or off")
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if *observations == "" {
		*observations = filepath.Join(filepath.Dir(filepath.Dir(*config)), "observations", "smart")
	}
	if *interval <= 0 {
		return errors.New("observation interval must be positive")
	}
	return collectLive(ctx, *config, *observations, *dir, *externalRewards, *interval)
}

func runRewardPolicy(args []string) error {
	fs := flag.NewFlagSet("logs reward-policy", flag.ContinueOnError)
	var requested *bool
	fs.Func("applied", "persist the Smart reward switch (true or false)", func(input string) error {
		if input != "true" && input != "false" {
			return errors.New("applied must be true or false")
		}
		value := input == "true"
		requested = &value
		return nil
	})
	_ = fs.Bool("json", true, "print JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("logs reward-policy does not accept positional arguments")
	}
	home := logDefaultPath(".runtime/mihomo")
	result, err := smartobserve.ExternalRewardPolicy(context.Background(), home, filepath.Join(home, "config.yaml"), requested)
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(result)
}

func runLogStorage(args []string) error {
	fs := flag.NewFlagSet("logs storage", flag.ContinueOnError)
	dir := fs.String("output-dir", logDefaultPath(".runtime/observations/smart"), "observation storage directory")
	developer := fs.String("developer-raw", "", "set developer raw retention to true or false (15 GiB total when enabled)")
	_ = fs.Bool("json", true, "print JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("logs storage does not accept positional arguments")
	}
	p, policyErr := smartobserve.ReadStoragePolicy(*dir)
	if policyErr != nil {
		if *developer != "" {
			return policyErr
		}
		p = smartobserve.StoragePolicy{SchemaVersion: 1, NormalBudget: smartobserve.DefaultStorageBudget}
	}
	if *developer != "" {
		if *developer != "true" && *developer != "false" {
			return errors.New("developer-raw must be true or false")
		}
		p.DeveloperRaw = *developer == "true"
		if err := smartobserve.WriteStoragePolicy(*dir, p); err != nil {
			return err
		}
	}
	status := liveStatus{LiveStats: smartobserve.LiveStats{State: "unavailable"}, Publication: "unavailable"}
	_ = readCollector(*dir, "status", &status)
	if policyErr != nil {
		status.Error = "developer policy unavailable"
	}
	dev := p
	dev.DeveloperRaw = true
	result := struct {
		liveStatus
		Version           int    `json:"schema_version"`
		PolicyUnavailable bool   `json:"developer_policy_unavailable,omitempty"`
		Requested         bool   `json:"developer_raw"`
		Storage           string `json:"scoring_storage"`
		Memory            int64  `json:"scoring_budget_bytes"`
		Budget            int64  `json:"developer_budget_bytes"`
		Total             int64  `json:"budget_bytes"`
		StateBudget       int64  `json:"state_budget_bytes"`
		Detail            int64  `json:"detail_budget_bytes"`
		Summary           int64  `json:"summary_budget_bytes"`
		Archive           int64  `json:"archive_budget_bytes"`
		DetailWindow      string `json:"detail_window"`
		SummaryWindow     string `json:"summary_window"`
		Refresh           string `json:"policy_refresh_interval"`
	}{
		liveStatus: status, Version: 1, PolicyUnavailable: policyErr != nil, Requested: p.DeveloperRaw, Storage: "memory", Memory: smartobserve.LiveBudget,
		Budget: dev.Budget(), Total: dev.Budget(), StateBudget: dev.StateBudget(), Detail: dev.DetailBudget(), Summary: dev.SummaryBudget(), Archive: dev.ArchiveBudget(),
		DetailWindow: smartobserve.DetailWindow.String(), SummaryWindow: smartobserve.SummaryWindow.String(), Refresh: time.Second.String(),
	}
	return json.NewEncoder(os.Stdout).Encode(result)
}

func logDefaultPath(relative string) string {
	if root := strings.TrimSpace(os.Getenv(workspace.EnvVar)); root != "" {
		return filepath.Join(root, relative)
	}
	return relative
}
