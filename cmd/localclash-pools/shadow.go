package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"os"
	"path/filepath"
	"time"

	"localclash/internal/poolcontract"
	"localclash/internal/poolprepare"
	"localclash/internal/runtimesupervision"
	"localclash/internal/shadowtraffic"
)

func shadowCommand(ctx context.Context, flags *flag.FlagSet, args []string) error {
	runtime := flags.String("runtime", "", "active Mihomo runtime directory")
	var policy string
	var follow bool
	if flags.Name() == "shadow-run" {
		flags.BoolVar(&follow, "follow", false, "reconnect after controller or Smart generation changes")
		flags.StringVar(&policy, "policy", "", "explicit shadow policy JSON file")
	}
	if err := flags.Parse(args); err != nil {
		return err
	}
	if !filepath.IsAbs(*runtime) || flags.NArg() != 0 {
		return errors.New("shadow commands require an absolute --runtime directory")
	}
	// Keep ephemeral state outside the material hashed for config-test.
	resolved, err := filepath.EvalSymlinks(*runtime)
	if err != nil {
		return err
	}
	dir := resolved + "-shadow-traffic"
	if flags.Name() == "shadow-report" {
		s, err := shadowtraffic.Report(dir, time.Now().UTC())
		if err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(s)
	}
	if policy == "" {
		return errors.New("shadow-run requires --policy")
	}
	raw, err := os.ReadFile(policy)
	if err != nil {
		return err
	}
	p, err := shadowtraffic.ReadPolicy(bytes.NewReader(raw))
	if err != nil {
		return err
	}
	checkPolicy := func() error {
		if b, err := os.ReadFile(policy); err != nil || !bytes.Equal(raw, b) {
			return errors.New("shadow policy changed, restart shadow-run")
		}
		return nil
	}
	run := func() error { return runGeneration(ctx, *runtime, dir, p, checkPolicy) }
	if !follow {
		return run()
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	return reconnect(ctx, dir, checkPolicy, run, time.Second)
}

func reconnect(ctx context.Context, dir string, check, run func() error, delay time.Duration) error {
	if err := shadowtraffic.StreamEvent(dir, "starting"); err != nil {
		return err
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := check(); err != nil {
			return err
		}
		start := time.Now()
		err := run()
		if ctx.Err() != nil {
			_ = shadowtraffic.StreamEvent(dir, "stopped")
			return ctx.Err()
		}
		if err == nil {
			return nil
		}
		if e := shadowtraffic.StreamEvent(dir, "gap"); e != nil {
			return e
		}
		if e := check(); e != nil {
			return e
		}
		if time.Since(start) > time.Minute {
			delay = time.Second
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
		delay = min(time.Minute, delay*2)
	}
}

func runGeneration(ctx context.Context, runtime, dir string, p shadowtraffic.Policy, checkPolicy func() error) error {
	live, config, err := readActiveRuntime(runtime)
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
	initial := live.state
	core, err := os.Open(initial.CorePath)
	if err != nil {
		return err
	}
	info, err := core.Stat()
	defer core.Close()
	if err != nil {
		return err
	}
	hash := sha256.New()
	if _, err := io.Copy(hash, core); err != nil || hex.EncodeToString(hash.Sum(nil)) != initial.CoreSHA256 {
		return errors.New("shadow core digest differs from active Smart generation")
	}
	worker := shadowtraffic.Worker{Dir: dir, Core: initial.CorePath, Policy: p}
	worker.Check = func() error {
		current, err := runtimesupervision.Read(runtime)
		if err != nil || current.State != runtimesupervision.StateRunning || current.PID != initial.PID || current.BootID != initial.BootID || current.ConfigSHA256 != initial.ConfigSHA256 || current.CoreSHA256 != initial.CoreSHA256 || current.CorePath != initial.CorePath {
			return errors.New("Smart generation changed, restart shadow-run")
		}
		if fi, err := os.Stat(initial.CorePath); err != nil || !os.SameFile(info, fi) || info.ModTime() != fi.ModTime() || info.Size() != fi.Size() {
			return errors.New("Smart binary changed")
		}
		return checkPolicy()
	}
	worker.Inventory = func(ctx context.Context) ([]shadowtraffic.Candidate, error) {
		sample, err := poolprepare.SampleAutomatic(ctx, input, live.client)
		if err != nil {
			return nil, err
		}
		history, err := readCFHistory(runtime)
		if err != nil {
			return nil, err
		}
		if err := worker.Check(); err != nil {
			return nil, err
		}
		return shadowtraffic.Candidates(input, sample, history.blocked()), nil
	}
	return worker.Run(ctx, live.client)
}
