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
	"localclash/internal/smartobserve"
	"localclash/internal/workspace"
)

func runLogs(args []string) error {
	if len(args) == 0 {
		return errors.New("logs requires collect, storage, observe, observations, rewards, reward-policy or import-report")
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
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if fs.NArg() != 0 {
			return errors.New("logs rewards does not accept positional arguments")
		}
		result, err := new(smartobserve.AdviceEngine).Update(*dir, time.Now())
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

func runLogCollector(args []string) error {
	fs := flag.NewFlagSet("logs collect", flag.ContinueOnError)
	config := fs.String("config", logDefaultPath(".runtime/mihomo/config.yaml"), "read-only Mihomo config for controller address and secret")
	dir := fs.String("output-dir", logDefaultPath(".runtime/observations/archive"), "bounded collector spool / developer raw archive")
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
	if err := os.MkdirAll(*dir, 0700); err != nil {
		return err
	}
	if err := smartobserve.PrepareStorage(*observations, time.Now()); err != nil {
		return err
	}
	if _, err := smartobserve.MaintainStorage(*observations, time.Now()); err != nil {
		return err
	}
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	results := make(chan error, 2)
	go func() {
		results <- logarchive.RunWithStorage(ctx, *config, *dir, func(path string) error {
			_, err := smartobserve.CollectSegment(*observations, path, time.Now())
			return err
		}, func() (logarchive.StoragePolicy, error) {
			p, err := smartobserve.ReadStoragePolicy(*observations)
			window := smartobserve.DetailWindow
			if p.DeveloperRaw {
				window = logarchive.Window
			}
			return logarchive.StoragePolicy{Budget: p.ArchiveBudget() - 64<<10, Window: window, KeepRaw: p.DeveloperRaw}, err
		}, smartobserve.IsObservation)
	}()
	wake := make(chan struct{}, 1)
	publisherDone := make(chan struct{})
	if *externalRewards != "off" {
		go func() {
			defer close(publisherDone)
			smartobserve.RunRewardPublisher(ctx, *observations, *config, *externalRewards, wake, func(status smartobserve.PublishStatus) {
				if status.Error != "" {
					fmt.Fprintf(os.Stderr, "external rewards (%s): %s\n", status.State, status.Error)
				}
			})
		}()
	} else {
		close(publisherDone)
	}
	go func() {
		results <- smartobserve.RunWithPollHook(ctx, *observations, *dir, *interval, func() {
			if *externalRewards != "off" {
				select {
				case wake <- struct{}{}:
				default:
				}
			}
		})
	}()
	first := <-results
	stop()
	second := <-results
	<-publisherDone
	_, flushErr := smartobserve.Collect(*observations, *dir, time.Now())
	return errors.Join(first, second, flushErr)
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
	p, err := smartobserve.ReadStoragePolicy(*dir)
	if err != nil {
		return err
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
	return json.NewEncoder(os.Stdout).Encode(map[string]any{"schema_version": 1, "developer_raw": p.DeveloperRaw, "budget_bytes": p.Budget(), "normal_budget_bytes": p.NormalBudget, "detail_window": smartobserve.DetailWindow.String(), "summary_window": smartobserve.SummaryWindow.String(), "policy_refresh_interval": logarchive.SweepInterval.String()})
}

func logDefaultPath(relative string) string {
	if root := strings.TrimSpace(os.Getenv(workspace.EnvVar)); root != "" {
		return filepath.Join(root, relative)
	}
	return relative
}
