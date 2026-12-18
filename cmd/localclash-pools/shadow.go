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
	if flags.Name() == "shadow-run" {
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
	live, config, err := readActiveRuntime(*runtime)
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
	worker.Inventory = func(ctx context.Context) ([]shadowtraffic.Candidate, error) {
		sample, err := poolprepare.SampleAutomatic(ctx, input, live.client)
		if err != nil {
			return nil, err
		}
		history, err := readCFHistory(*runtime)
		if err != nil {
			return nil, err
		}
		current, err := runtimesupervision.Read(*runtime)
		if err != nil || current.State != runtimesupervision.StateRunning || current.PID != initial.PID || current.BootID != initial.BootID || current.ConfigSHA256 != initial.ConfigSHA256 || current.CoreSHA256 != initial.CoreSHA256 || current.CorePath != initial.CorePath {
			return nil, errors.New("Smart generation changed, restart shadow-run")
		}
		if fi, err := os.Stat(initial.CorePath); err != nil || !os.SameFile(info, fi) || info.ModTime() != fi.ModTime() || info.Size() != fi.Size() {
			return nil, errors.New("Smart binary changed")
		}
		if b, err := os.ReadFile(policy); err != nil || !bytes.Equal(raw, b) {
			return nil, errors.New("shadow policy changed, restart shadow-run")
		}
		return shadowtraffic.Candidates(input, sample, history.blocked()), nil
	}
	return worker.Run(ctx, live.client)
}
