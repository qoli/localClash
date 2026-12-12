// Package poollaunch starts qualification in the independent pool worker.
package poollaunch

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"localclash/internal/capability"
	"localclash/internal/localconfig"
	"localclash/internal/poolcontract"
	"localclash/internal/updateproof"

	"gopkg.in/yaml.v3"
)

type Options struct {
	ReuseRecent bool
	Enhanced    bool
	Workspace   string
	Core        string
	Runtime     string
}

func Prepare(ctx context.Context, opts Options, cfg localconfig.Config, doc map[string]any) ([]capability.Result, error) {
	profiles := make([]string, 0, len(cfg.ProxyGroups))
	for _, group := range cfg.ProxyGroups {
		if group.Capability == poolcontract.RetiredYouTubeBulkCapability || group.Capability == poolcontract.RetiredAutoCapability {
			continue
		}
		profile := group.Capability
		if pool, ok := poolcontract.ResolveGroup(profile, group.SmartPriority); ok {
			profile = pool.Capability
		}
		profiles = append(profiles, profile)
	}
	return PrepareProfiles(ctx, opts, profiles, doc)
}

func PrepareProfiles(ctx context.Context, opts Options, profiles []string, doc map[string]any) ([]capability.Result, error) {

	profiles = capability.Profiles(profiles)
	if len(profiles) == 0 {
		return nil, nil
	}
	for _, profile := range profiles {
		if _, ok := poolcontract.Lookup(profile); !ok {
			return nil, fmt.Errorf("unsupported proxy-group capability: %s", profile)
		}
	}
	input, err := poolcontract.FromSubscription(doc)
	if err != nil {
		return nil, err
	}
	data, err := yaml.Marshal(input)
	if err != nil {
		return nil, fmt.Errorf("encode pool worker input: %w", err)
	}
	binary, err := filepath.Abs(poolcontract.WorkerPath(opts.Workspace))
	if err != nil {
		return nil, err
	}
	if opts.Runtime == "" {
		return nil, fmt.Errorf("pool worker runtime directory is required")
	}
	runtimeDir, err := filepath.Abs(opts.Runtime)
	if err != nil {
		return nil, err
	}
	// Skip only complete, unchanged preparations. An explicit test or any
	// revision/worker/core/filter change still requires fresh communication.
	proofPath := filepath.Join(filepath.Dir(runtimeDir), "one-click-pools.json")
	source := ""
	if opts.ReuseRecent {
		core, worker := updateproof.File(opts.Core), updateproof.File(binary)
		if core != "" && worker != "" {
			source = fmt.Sprintf("%s/%s/%s/%t/%s", input.Revision, core, worker, opts.Enhanced, strings.Join(profiles, ","))
			previous := updateproof.Read(proofPath)
			if age := time.Since(previous.At); age >= 0 && age < 10*time.Minute && previous.Matches(source, providerHashes(runtimeDir, input.Revision, profiles)) {
				fmt.Fprintln(os.Stderr, "one-click: unchanged recent qualified pools, skipping preparation")
				return nil, nil
			}
		}
	}
	cmd := exec.CommandContext(ctx, binary, "prepare", "--core", opts.Core, "--runtime", runtimeDir, "--pools", strings.Join(profiles, ","))
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 20 * time.Second
	cmd.Stdin = bytes.NewReader(data)
	var diagnostics bytes.Buffer
	cmd.Stderr = &diagnostics
	output, err := cmd.Output()
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if message := strings.TrimSpace(diagnostics.String()); message != "" {
			return nil, fmt.Errorf("prepare qualified pools: %w: %s", err, message)
		}
		return nil, fmt.Errorf("start pool worker from %s (install matching localClash base assets): %w", binary, err)
	}
	if os.Getenv(capability.ChatGPTProbeTimingsEnv) == "1" {
		_, _ = diagnostics.WriteTo(os.Stderr)
	}
	var results []capability.Result
	if err := json.Unmarshal(output, &results); err != nil {
		return nil, fmt.Errorf("read pool worker result: %w", err)
	}
	if source != "" && len(results) == len(profiles) {
		for _, result := range results {
			if !result.ShouldPublish() || result.QualifiedCount == 0 {
				return results, nil
			}
		}
		proof := updateproof.Receipt{Source: source, Local: providerHashes(runtimeDir, input.Revision, profiles)}
		if err := proof.Save(proofPath); err != nil {
			fmt.Fprintln(os.Stderr, "one-click: cannot cache pool proof:", err)
		}
	}
	return results, nil
}

func providerHashes(dir, revision string, profiles []string) string {
	var hashes strings.Builder
	for _, profile := range profiles {
		pool, ok := poolcontract.Lookup(profile)
		if !ok {
			return ""
		}
		path := filepath.Join(dir, pool.Path(revision))
		if valid, err := poolcontract.PreparedProvider(pool, path); err != nil || !valid {
			return ""
		}
		digest := updateproof.File(path)
		if digest == "" {
			return ""
		}
		hashes.WriteString(digest)
	}
	return hashes.String()
}
