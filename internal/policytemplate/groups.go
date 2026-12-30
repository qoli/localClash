package policytemplate

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"localclash/internal/localconfig"
	"localclash/internal/rules"
)

const ChoicesFilename = "localclash-policy-groups.json"

// Choices records only explicit user decisions. Unmentioned groups follow
// the installed template, including defaults introduced by later releases.
type Choices map[string]bool

type choiceFile struct {
	Version int     `json:"version"`
	Groups  Choices `json:"groups"`
}

type GroupStatus struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Required bool   `json:"required"`
	Default  bool   `json:"default"`
	Enabled  bool   `json:"enabled"`
	Fallback string `json:"fallback,omitempty"`
}

type groupFile struct {
	ID            string                            `json:"id"`
	Name          string                            `json:"name"`
	PolicyGroup   localconfig.PolicyGroup           `json:"policy_group"`
	ProxyGroups   map[string]localconfig.ProxyGroup `json:"proxy_groups,omitempty"`
	FallbackGroup string                            `json:"fallback_group,omitempty"`
	Bindings      struct {
		Packs []struct {
			Source string `json:"source"`
			Pack   string `json:"pack"`
		} `json:"packs,omitempty"`
		CustomRules    []string `json:"custom_rules,omitempty"`
		TransportRules []string `json:"transport_rules,omitempty"`
	} `json:"bindings"`
}

var groupID = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

func readStrict(path string, value any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(value); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return fmt.Errorf("%s: unexpected trailing JSON", path)
	}
	return nil
}

func LoadChoices(dir string) (Choices, error) {
	var file choiceFile
	path := filepath.Join(dir, ChoicesFilename)
	if err := readStrict(path, &file); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Choices{}, nil
		}
		return nil, err
	}
	if file.Version != 1 || file.Groups == nil {
		return nil, fmt.Errorf("%s: expected group choices version 1", path)
	}
	return file.Groups, nil
}

func SaveChoices(dir string, choices Choices) error {
	data, err := json.MarshalIndent(choiceFile{Version: 1, Groups: choices}, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".policy-groups-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err := f.Write(append(data, '\n')); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), filepath.Join(dir, ChoicesFilename))
}

// Locate bindings by identity, never by position. A module can only replace
// the target of a rule already declared by minimal.
func routingTargets(c *localconfig.Config) (map[string]*string, error) {
	targets := map[string]*string{}
	for i, p := range c.Packs {
		targets["pack:"+packKey(p.Source, p.Pack)] = &c.Packs[i].Target
	}
	for i, r := range c.CustomRules {
		targets["custom:"+r.ID] = &c.CustomRules[i].Target
	}
	for i, r := range c.TransportRules {
		targets["transport:"+r.ID] = &c.TransportRules[i].Target
	}
	if len(targets) != len(c.Packs)+len(c.CustomRules)+len(c.TransportRules) {
		return nil, errors.New("minimal has duplicate rule identities")
	}
	return targets, nil
}

func (g groupFile) keys() []string {
	var keys []string
	for _, p := range g.Bindings.Packs {
		keys = append(keys, "pack:"+packKey(p.Source, p.Pack))
	}
	for _, id := range g.Bindings.CustomRules {
		keys = append(keys, "custom:"+id)
	}
	for _, id := range g.Bindings.TransportRules {
		keys = append(keys, "transport:"+id)
	}
	return keys
}

func loadGroup(dir, id string, required bool) (groupFile, error) {
	var g groupFile
	if !groupID.MatchString(id) {
		return g, fmt.Errorf("invalid group id %q", id)
	}
	subdir := "groups"
	if required {
		subdir = "pools"
	}
	path := filepath.Join(dir, subdir, id+".json")
	if err := readStrict(path, &g); err != nil {
		return g, err
	}
	if g.ID != id || strings.TrimSpace(g.Name) == "" || g.PolicyGroup.Mode != "manual" || len(g.PolicyGroup.Exits) == 0 || len(g.keys()) == 0 {
		return g, fmt.Errorf("%s: expected group %q with a name, selector and bindings", path, id)
	}
	if required != (len(g.ProxyGroups) > 0) || (required && g.FallbackGroup != "") {
		return g, fmt.Errorf("%s: only required groups may define pool exits and pools cannot be optional", path)
	}
	for name, p := range g.ProxyGroups {
		if p.Capability == "" || !slices.Contains(g.PolicyGroup.Exits, name) {
			return g, fmt.Errorf("%s: invalid or unused pool exit %q", path, name)
		}
	}
	return g, nil
}

func compose(template File, choices Choices) (localconfig.Config, []GroupStatus, error) {
	dir := filepath.Dir(template.Path)
	base, err := loadFile(filepath.Join(dir, TemplateMinimal+".json"))
	if err != nil {
		return localconfig.Config{}, nil, err
	}
	c := base.Config
	if base.ID != TemplateMinimal || len(base.Patches) != 0 || c.FallbackTarget != rules.TerminalDirect || len(c.ProxyGroups) == 0 || len(c.PolicyGroups) == 0 {
		return localconfig.Config{}, nil, errors.New("localclash-default requires a standalone minimal base with DIRECT fallback")
	}
	c.PolicyTemplate = template.ID
	targets, err := routingTargets(&c)
	if err != nil {
		return localconfig.Config{}, nil, err
	}
	if !slices.Contains(template.RequiredGroups, "chatgpt") || !slices.Contains(template.RequiredGroups, "smtp") {
		return localconfig.Config{}, nil, errors.New("localclash-default requires chatgpt and smtp pool groups")
	}
	// Check every catalog entry, including inactive groups, before applying
	// any binding. No optional group may depend on a sibling for its exits.
	names := map[string]bool{}
	for name := range c.ProxyGroups {
		names[name] = true
	}
	for name := range c.PolicyGroups {
		names[name] = true
	}
	owners := map[string]string{}
	modules := map[string]groupFile{}
	enabled := map[string]bool{}
	var statuses []GroupStatus
	ids := slices.Concat(template.RequiredGroups, template.Groups)
	for i, id := range ids {
		required := i < len(template.RequiredGroups)
		if _, ok := modules[id]; ok {
			return localconfig.Config{}, nil, fmt.Errorf("duplicate group %q", id)
		}
		g, err := loadGroup(dir, id, required)
		if err != nil {
			return localconfig.Config{}, nil, err
		}
		for _, exit := range g.PolicyGroup.Exits {
			_, proxy := c.ProxyGroups[exit]
			_, policy := c.PolicyGroups[exit]
			_, pool := g.ProxyGroups[exit]
			if !proxy && !policy && !pool && !rules.IsTerminalAction(exit) {
				return localconfig.Config{}, nil, fmt.Errorf("group %q references unknown exit %q", id, exit)
			}
		}
		addName := func(name string) error {
			if names[name] || rules.IsTerminalAction(name) || name != strings.TrimSpace(name) || name == "" {
				return fmt.Errorf("duplicate or invalid group name %q", name)
			}
			names[name] = true
			return localconfig.ValidateMutablePolicyGroupName(name)
		}
		if err := addName(g.Name); err != nil {
			return localconfig.Config{}, nil, err
		}
		for name := range g.ProxyGroups {
			if err := addName(name); err != nil {
				return localconfig.Config{}, nil, err
			}
		}
		for _, key := range g.keys() {
			if targets[key] == nil {
				return localconfig.Config{}, nil, fmt.Errorf("group %q references missing minimal rule %q", id, key)
			}
			if prev := owners[key]; prev != "" {
				return localconfig.Config{}, nil, fmt.Errorf("rule %q bound by both %q and %q", key, prev, id)
			}
			owners[key] = id
		}
		modules[id] = g
		recommended := slices.Contains(template.DefaultGroups, id)
		enabled[id] = required || recommended
		if on, ok := choices[id]; ok && !required {
			enabled[id] = on
		}
		statuses = append(statuses, GroupStatus{ID: id, Name: g.Name, Required: required, Default: recommended, Enabled: enabled[id]})
	}
	seen := map[string]bool{}
	for _, id := range template.DefaultGroups {
		if seen[id] || !slices.Contains(template.Groups, id) {
			return localconfig.Config{}, nil, fmt.Errorf("invalid default group %q", id)
		}
		seen[id] = true
	}
	for id := range choices {
		if !slices.Contains(template.Groups, id) {
			return localconfig.Config{}, nil, fmt.Errorf("group %q is not selectable", id)
		}
	}
	for i, status := range statuses {
		g := modules[status.ID]
		target := ""
		if parent := g.FallbackGroup; parent != "" {
			if !slices.Contains(template.Groups, parent) || modules[parent].FallbackGroup != "" {
				return localconfig.Config{}, nil, fmt.Errorf("group %q has invalid fallback group %q", g.ID, parent)
			}
			if enabled[parent] {
				target = modules[parent].Name
			}
		}
		if !status.Required {
			statuses[i].Fallback = target
			if target == "" {
				statuses[i].Fallback = *targets[g.keys()[0]]
			}
		}
		if status.Enabled {
			c.PolicyGroups[g.Name] = g.PolicyGroup
			for name, group := range g.ProxyGroups {
				c.ProxyGroups[name] = group
			}
			target = g.Name
		}
		if target != "" {
			for _, key := range g.keys() {
				*targets[key] = target
			}
		}
	}
	return c, statuses, nil
}
