package configrender

import (
	"context"
	"maps"
	"path/filepath"
	"slices"

	"localclash/internal/mihomotest"
	"localclash/internal/poolcontract"
	"localclash/internal/runtimeprofile"
)

// Only split the built-in all-selectable exit. A custom subset of the same
// name must never be widened by a backup group.
func configureAutomatic(config map[string]any, opts Options, input poolcontract.Input, selectable []string) {
	groups, _ := config["proxy-groups"].([]map[string]any)
	var primary map[string]any
	for _, g := range groups {
		switch g["name"] {
		case poolcontract.FullGroup:
			return
		case poolcontract.AutomaticGroup:
			primary = g
		}
	}
	nodes, _ := primary["proxies"].([]string)
	if primary["type"] != "smart" || len(nodes) == 0 || !sameMembers(nodes, selectable) {
		return
	}
	for _, proxy := range input.Proxies {
		if proxy["name"] == poolcontract.FullGroup || proxy["name"] == poolcontract.RejectName {
			return
		}
	}

	core := opts.StagedCore
	if core == "" {
		core = filepath.Join(filepath.Dir(opts.RuntimeProfilePath), runtimeprofile.SmartCorePath)
	}
	if filepath.Base(core) != runtimeprofile.ManagedSmartCoreName {
		return
	}
	version, err := mihomotest.CoreVersion(context.Background(), core)
	if err != nil || !poolcontract.SupportsFallback(version) {
		return
	}

	backup := maps.Clone(primary)
	backup["name"] = poolcontract.FullGroup
	backup["hidden"] = true
	// The worker needs fresh health data even while every primary dial succeeds.
	backup["lazy"] = false
	config["proxy-groups"] = append(groups, backup)

	pool := poolcontract.Automatic()
	delete(primary, "proxies")
	primary["use"] = []string{pool.Provider}
	primary["empty-fallback"] = "REJECT"
	primary["exclude-filter"] = poolcontract.AutomaticExclude
	primary["fallback-group"] = poolcontract.FullGroup
	primary["fallback-on"] = poolcontract.FallbackOn()

	providers, _ := config["proxy-providers"].(map[string]any)
	if providers == nil {
		providers = make(map[string]any)
		config["proxy-providers"] = providers
	}
	providers[pool.Provider] = fileProvider(pool, input.Revision)
	config[poolcontract.RevisionKey] = input.Revision
}

func sameMembers(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	if slices.Equal(a, b) {
		return true
	}
	left, right := slices.Clone(a), slices.Clone(b)
	slices.Sort(left)
	slices.Sort(right)
	return slices.Equal(left, right)
}

func fileProvider(pool poolcontract.Pool, revision string) map[string]any {
	return map[string]any{
		"type":    "file",
		"path":    "./" + filepath.ToSlash(pool.Path(revision)),
		"payload": []map[string]any{poolcontract.Reject()},
	}
}
