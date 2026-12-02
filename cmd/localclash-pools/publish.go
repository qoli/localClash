package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"localclash/internal/capability"
	"localclash/internal/corerun"
	"localclash/internal/mihomoapi"
	"localclash/internal/poolcontract"
	"localclash/internal/proxyprobe"
	"localclash/internal/runtimesupervision"

	"gopkg.in/yaml.v3"
)

type activeRuntime struct {
	workDir string
	state   runtimesupervision.State
	client  *mihomoapi.Client
}

func (live *activeRuntime) videoDegradations(ctx context.Context, data []byte, pool poolcontract.Pool, since time.Time) (map[string]bool, error) {
	var config struct {
		Groups []struct {
			Name string   `yaml:"name"`
			Type string   `yaml:"type"`
			Use  []string `yaml:"use"`
		} `yaml:"proxy-groups"`
	}
	if err := yaml.Unmarshal(data, &config); err != nil {
		return nil, errors.New("decode Smart groups using the automatic pool")
	}
	var degraded map[string]bool
	for _, group := range config.Groups {
		if group.Type != "smart" || !slices.Contains(group.Use, pool.Provider) {
			continue
		}
		observed, err := live.smartVideoDegradations(ctx, group.Name, since, time.Now())
		if err != nil {
			return nil, err
		}
		if observed == nil {
			continue
		}
		if degraded == nil {
			degraded = make(map[string]bool)
		}
		maps.Copy(degraded, observed)
	}
	return degraded, nil
}

func (live *activeRuntime) smartVideoDegradations(ctx context.Context, name string, since, now time.Time) (map[string]bool, error) {
	var group struct {
		Type  string `json:"type"`
		Video *[]struct {
			Node       string    `json:"node"`
			Network    string    `json:"network"`
			ObservedAt time.Time `json:"observed_at"`
			Until      time.Time `json:"until"`
		} `json:"videoDegradations"`
	}
	if err := live.readJSON(ctx, "/proxies/", name, &group); err != nil {
		return nil, fmt.Errorf("read Smart video degradation for %q: %w", name, err)
	}
	if group.Type != "Smart" {
		return nil, fmt.Errorf("invalid Smart group response for %q", name)
	}
	if group.Video == nil {
		return nil, nil
	}
	degraded := make(map[string]bool)
	for _, event := range *group.Video {
		node := strings.TrimSpace(event.Node)
		if node == "" || (event.Network != "tcp" && event.Network != "udp") || event.ObservedAt.IsZero() || !event.Until.After(event.ObservedAt) {
			return nil, fmt.Errorf("invalid Smart video degradation for %q", name)
		}
		if now.Before(event.Until) || (!since.IsZero() && event.ObservedAt.After(since)) {
			degraded[node] = true
		}
	}
	return degraded, nil
}

func refresh(ctx context.Context, workDir string, enhancedFilter bool, since time.Time) ([]capability.Result, error) {
	return refreshProfiles(ctx, workDir, enhancedFilter, since, nil)
}

// A startup catch-up refreshes only missing qualifications; periodic rounds
// continue to refresh every enabled pool.
func refreshProfiles(ctx context.Context, workDir string, enhancedFilter bool, since time.Time, profiles []string) ([]capability.Result, error) {
	live, data, err := readActiveRuntime(workDir)
	if err != nil {
		return nil, err
	}
	defer live.client.HTTPClient.CloseIdleConnections()
	input, pools, err := decodePoolConfig(data)
	if err != nil || len(pools) == 0 {
		return nil, err
	}
	if len(profiles) > 0 {
		pools = slices.DeleteFunc(pools, func(pool poolcontract.Pool) bool {
			return !slices.Contains(profiles, pool.Capability)
		})
	}
	for _, pool := range pools {
		if _, err := live.members(ctx, pool); err != nil {
			return nil, err
		}
	}
	return rebuild(ctx, input, pools, live, data, enhancedFilter, since)
}

func decodePoolConfig(data []byte) (poolcontract.Input, []poolcontract.Pool, error) {
	var config struct {
		Disabled  bool             `yaml:"x-localclash-pools-disabled"`
		Revision  string           `yaml:"x-localclash-pool-revision"`
		Proxies   []map[string]any `yaml:"proxies"`
		Providers map[string]struct {
			Type string `yaml:"type"`
			Path string `yaml:"path"`
		} `yaml:"proxy-providers"`
	}
	if err := yaml.Unmarshal(data, &config); err != nil {
		return poolcontract.Input{}, nil, errors.New("decode loaded Mihomo pool configuration")
	}
	if config.Disabled {
		return poolcontract.Input{}, nil, nil
	}
	input, err := poolcontract.NewInput(config.Proxies)
	if err != nil {
		return poolcontract.Input{}, nil, err
	}
	if input.Revision != config.Revision {
		return poolcontract.Input{}, nil, errors.New("loaded configuration has no matching managed pool revision")
	}
	var pools []poolcontract.Pool
	for _, pool := range poolcontract.All() {
		provider, exists := config.Providers[pool.Provider]
		if !exists {
			continue
		}
		if provider.Type != "file" || filepath.Clean(provider.Path) != pool.Path(input.Revision) {
			return poolcontract.Input{}, nil, fmt.Errorf("loaded provider %s has an unexpected type or path", pool.Provider)
		}
		pools = append(pools, pool)
	}
	if len(pools) == 0 {
		return poolcontract.Input{}, nil, errors.New("loaded configuration has no managed pool providers")
	}
	return input, pools, nil
}

func readActiveRuntime(workDir string) (*activeRuntime, []byte, error) {
	state, err := runtimesupervision.Read(workDir)
	if err != nil {
		return nil, nil, fmt.Errorf("read active Mihomo generation: %w", err)
	}
	if state.State != runtimesupervision.StateRunning {
		return nil, nil, errors.New("managed Mihomo is not running")
	}
	boot, err := runtimesupervision.CurrentBootID()
	if err != nil || state.BootID != boot {
		return nil, nil, errors.New("managed Mihomo generation is from another boot")
	}
	if err := corerun.ValidateManagedRuntimeProcess(state.PID, state.CorePath, state.ConfigPath, workDir, state.LauncherPath); err != nil {
		return nil, nil, fmt.Errorf("verify active Mihomo process: %w", err)
	}
	data, err := os.ReadFile(state.ConfigPath)
	if err != nil {
		return nil, nil, err
	}
	hash := sha256.Sum256(data)
	if hex.EncodeToString(hash[:]) != state.ConfigSHA256 {
		return nil, nil, errors.New("rendered configuration differs from the loaded Mihomo generation")
	}
	var endpoints struct {
		Controller string `yaml:"external-controller"`
		Secret     string `yaml:"secret"`
	}
	if err := yaml.Unmarshal(data, &endpoints); err != nil {
		return nil, nil, errors.New("decode loaded Mihomo controller settings")
	}
	client, err := mihomoapi.New(endpoints.Controller, endpoints.Secret)
	if err != nil {
		return nil, nil, err
	}
	host, _, err := net.SplitHostPort(client.Controller)
	if ip := net.ParseIP(host); err != nil || (host != "localhost" && (ip == nil || !ip.IsLoopback())) {
		return nil, nil, errors.New("pool refresh requires a local Mihomo controller")
	}
	client.HTTPClient = &http.Client{
		Transport: &http.Transport{},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return &activeRuntime{workDir: workDir, state: state, client: client}, data, nil
}

func providerPath(pool poolcontract.Pool) string {
	return "/providers/proxies/" + pool.Provider
}

func (live *activeRuntime) members(ctx context.Context, pool poolcontract.Pool) ([]string, error) {
	var provider struct {
		Proxies []struct{ Name string } `json:"proxies"`
	}
	if err := live.readJSON(ctx, "/providers/proxies/", pool.Provider, &provider); err != nil {
		return nil, fmt.Errorf("read Mihomo provider %s: %w", pool.Provider, err)
	}
	if provider.Proxies == nil {
		return nil, errors.New("Mihomo provider response has no proxy list")
	}
	names := make([]string, 0, len(provider.Proxies))
	for _, proxy := range provider.Proxies {
		if proxy.Name == "" {
			return nil, errors.New("Mihomo provider response has an unnamed proxy")
		}
		names = append(names, proxy.Name)
	}
	return names, nil
}

func (live *activeRuntime) readJSON(ctx context.Context, prefix, name string, result any) error {
	return live.requestJSON(ctx, http.MethodGet, prefix, name, nil, result)
}

func (live *activeRuntime) requestJSON(ctx context.Context, method, prefix, name string, input, result any) error {
	ctx, cancel := context.WithTimeout(ctx, mihomoapi.DefaultTimeout)
	defer cancel()
	address := url.URL{Scheme: "http", Host: live.client.Controller, Path: prefix + name, RawPath: prefix + url.PathEscape(name)}
	var body *bytes.Reader
	if input == nil {
		body = bytes.NewReader(nil)
	} else {
		data, err := json.Marshal(input)
		if err != nil {
			return err
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, address.String(), body)
	if err != nil {
		return err
	}
	if live.client.Secret != "" {
		req.Header.Set("Authorization", "Bearer "+live.client.Secret)
	}
	if input != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := live.client.HTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	if result == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(result)
}

func (live *activeRuntime) update(ctx context.Context, pool poolcontract.Pool, expected []string) error {
	_, err := live.client.Request(ctx, mihomoapi.RequestOptions{Method: http.MethodPut, Path: providerPath(pool)})
	if err != nil {
		return err
	}
	got, err := live.members(ctx, pool)
	if err != nil {
		return err
	}
	if !slices.Equal(got, expected) {
		return fmt.Errorf("Mihomo provider membership mismatch (expected %d, read %d)", len(expected), len(got))
	}
	return nil
}

func publish(ctx context.Context, live *activeRuntime, pool poolcontract.Pool, path string, input poolcontract.Input, result capability.Result) error {
	data, names, err := poolcontract.ResultProviderData(pool, input, result)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return runtimesupervision.WithLock(live.workDir, func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		current, config, err := readActiveRuntime(live.workDir)
		if err != nil {
			return err
		}
		defer current.client.HTTPClient.CloseIdleConnections()
		if err := verifyPoolInputs(live.state, current.state, config, pool, input.Revision); err != nil {
			return err
		}
		var chatGPTGroups []string
		if poolcontract.IsChatGPT(pool.Capability) {
			chatGPTGroups, err = chatGPTSmartGroups(config, pool.Provider)
			if err != nil {
				return err
			}
			if len(chatGPTGroups) > 0 {
				members, err := poolcontract.ChatGPTProviderMembers(data)
				if err != nil {
					return err
				}
				for i, name := range names {
					names[i] = members[name]
				}
			}
		}
		return current.publishProvider(ctx, pool, path, data, names, chatGPTGroups)
	})
}

func verifyPoolInputs(previous, current runtimesupervision.State, config []byte, pool poolcontract.Pool, revision string) error {
	if current.CoreSHA256 != previous.CoreSHA256 {
		return errors.New("Mihomo core changed during pool qualification")
	}
	if current.ConfigSHA256 == previous.ConfigSHA256 {
		return nil
	}
	// A reload can retain the exact proxy definitions and provider that were probed.
	input, pools, err := decodePoolConfig(config)
	if err != nil {
		return fmt.Errorf("verify pool after Mihomo configuration changed: %w", err)
	}
	if input.Revision != revision || !slices.Contains(pools, pool) {
		return errors.New("Mihomo pool inputs changed during qualification")
	}
	return nil
}

// A missing file can be legitimate on the first refresh. Validate the inline
// seed against the actual loaded members before using it as the rollback image.
func (live *activeRuntime) bootstrapProvider(pool poolcontract.Pool, members []string) ([]byte, error) {
	var data []byte
	var expected []string
	var err error
	if pool.Capability == poolcontract.BulkCapability {
		config, err := os.ReadFile(live.state.ConfigPath)
		if err != nil {
			return nil, err
		}
		input, _, err := decodePoolConfig(config)
		if err != nil {
			return nil, err
		}
		names, err := proxyprobe.SelectableNames(input.Proxies)
		if err != nil {
			return nil, err
		}
		data, expected, err = poolcontract.ResultProviderData(pool, input, poolcontract.BulkSeed(names))
		if err != nil {
			return nil, err
		}
	} else {
		data, expected, err = poolcontract.ProviderData(pool, poolcontract.Input{}, nil, nil)
		if err != nil {
			return nil, err
		}
	}
	if !slices.Equal(members, expected) {
		return nil, errors.New("loaded provider has members but its provider file is missing")
	}
	return data, nil
}

func (live *activeRuntime) publishProvider(ctx context.Context, pool poolcontract.Pool, path string, data []byte, names, chatGPTGroups []string) error {
	previous, err := os.ReadFile(path)
	missing := errors.Is(err, os.ErrNotExist)
	if err != nil && !missing {
		return fmt.Errorf("read published provider before update: %w", err)
	}
	previousNames, err := live.members(ctx, pool)
	if err != nil {
		return err
	}
	if missing {
		previous, err = live.bootstrapProvider(pool, previousNames)
		if err != nil {
			return err
		}
	}
	if !missing && bytes.Equal(previous, data) && slices.Equal(previousNames, names) {
		return nil
	}
	var fixed []chatGPTFixedSelection
	if len(chatGPTGroups) > 0 {
		fixed, err = live.chatGPTProviderChanges(ctx, chatGPTGroups, previous, data)
		if err != nil {
			return err
		}
	}
	if err := poolcontract.WriteFile(path, data); err != nil {
		return err
	}
	err = live.update(ctx, pool, names)
	if err == nil {
		err = live.restoreChatGPTFixedSelections(ctx, fixed, false)
	}
	if err != nil {
		if rollbackErr := poolcontract.WriteFile(path, previous); rollbackErr != nil {
			return errors.Join(err, fmt.Errorf("restore provider file: %w", rollbackErr))
		}
		rollbackCtx := context.WithoutCancel(ctx)
		if rollbackErr := live.update(rollbackCtx, pool, previousNames); rollbackErr != nil {
			return errors.Join(err, rollbackErr)
		}
		return errors.Join(err, live.restoreChatGPTFixedSelections(rollbackCtx, fixed, true))
	}
	return nil
}
