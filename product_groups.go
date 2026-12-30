package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"localclash/internal/appinit"
	"localclash/internal/configpatch"
	"localclash/internal/localconfig"
	"localclash/internal/mihomoapi"
	"localclash/internal/mihomotest"
	"localclash/internal/policytemplate"
	"localclash/internal/rules"
	"localclash/internal/runtimesupervision"
)

type productGroupStatus struct {
	Template  string                       `json:"template"`
	Supported bool                         `json:"supported"`
	Groups    []policytemplate.GroupStatus `json:"groups"`
	Reloaded  bool                         `json:"reloaded"`
}

func runProductGroups(args []string, state appinit.RuntimeState) error {
	flags := flag.NewFlagSet("config groups", flag.ContinueOnError)
	asJSON := flags.Bool("json", false, "print product JSON response")
	var id string
	var enable bool
	selectGroup := func(on bool) func(string) error {
		return func(value string) error {
			if id != "" || value == "" {
				return errors.New("specify exactly one group")
			}
			id, enable = value, on
			return nil
		}
	}
	flags.Func("add", "enable one official group", selectGroup(true))
	flags.Func("remove", "remove one official group", selectGroup(false))
	if err := flags.Parse(args); err != nil {
		return err
	}
	if !*asJSON || flags.NArg() != 0 {
		return errors.New("usage: localclash config groups [--add <id> | --remove <id>] --json")
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	var status productGroupStatus
	var changed bool
	run := func() error {
		var err error
		status, changed, err = productGroups(ctx, state, id, enable)
		return err
	}
	var err error
	if id == "" {
		err = run()
	} else {
		err = runtimesupervision.WithLock(state.Paths.RuntimeRoot, run)
	}
	if err != nil {
		return err
	}
	summary := "Official routing groups read."
	if changed {
		summary = "Official routing groups updated."
	}
	return printProductOK(productEnvelope{OK: true, Changed: changed, Summary: summary, Status: status, Changes: changedIf(changed, "policy_groups_updated")})
}

func productGroups(ctx context.Context, state appinit.RuntimeState, id string, enable bool) (productGroupStatus, bool, error) {
	status := productGroupStatus{Groups: []policytemplate.GroupStatus{}}
	root := productWorkspaceRoot(state)
	configPath := productWorkspacePath(state, "localclash-intent.json")
	templates := productWorkspacePath(state, policytemplate.DefaultDir)
	current, err := localconfig.Load(configPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return status, false, err
	}
	status.Template = current.PolicyTemplate
	if current.PolicyTemplate != policytemplate.TemplateLocalClashDefault {
		if id != "" {
			return status, false, errors.New("group selection requires localclash-default")
		}
		return status, false, nil
	}
	choices, err := policytemplate.LoadChoices(root)
	if err != nil {
		return status, false, err
	}
	sources, summary, err := policytemplate.PatchSourcesWithChoices(templates, status.Template, choices)
	if err != nil {
		return status, false, err
	}
	registry := productWorkspacePath(state, configpatch.RegistryDirName)
	installed, err := configpatch.Load(registry)
	if err != nil {
		return status, false, err
	}
	if len(summary.Groups) == 0 || !installed.MatchesTemplate(sources) {
		if id != "" {
			return status, false, errors.New("sync the current policy template before changing groups")
		}
		return status, false, nil
	}
	status.Groups = summary.Groups
	status.Supported = true
	if id == "" {
		return status, false, nil
	}
	var selected *policytemplate.GroupStatus
	for i, g := range summary.Groups {
		if g.ID == id && !g.Required {
			selected = &summary.Groups[i]
			break
		}
	}
	if selected == nil {
		return status, false, fmt.Errorf("group %q is not selectable", id)
	}
	if selected.Enabled == enable {
		return status, false, nil
	}
	previous, err := mihomotest.ConfigSHA256(state.Paths.GeneratedConfig)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return status, false, err
	}
	choices[id] = enable
	status.Reloaded, err = applyValidatedConfig(ctx, state, previous, configChange{
		targets: []string{productWorkspacePath(state, policytemplate.ChoicesFilename), registry, configPath, productPacksPath(state)},
		install: func() error {
			if err := policytemplate.SaveChoices(root, choices); err != nil {
				return err
			}
			result, err := configpatch.ImportPolicyTemplate(ctx, configpatch.ImportTemplateOptions{
				PolicyTemplatesDir: templates, PolicyTemplate: current.PolicyTemplate, RegistryDir: registry,
				ConfigPath: configPath, RefreshTemplateOnly: true, SkipArtifactBuild: true,
			})
			if err != nil {
				return err
			}
			status.Groups = result.Template.Groups
			_, _, err = renderProductConfig(state)
			return err
		},
		afterReload: func() error {
			return verifyGroupRules(ctx, state.Paths.GeneratedConfig, selected.Name, enable)
		},
	})
	return status, err == nil, err
}

// Each selectable group owns at least one rule. Check the live rule table
// before committing the choice, even when the controller accepted the reload.
func verifyGroupRules(ctx context.Context, configPath, name string, enabled bool) error {
	client, err := mihomoapi.NewFromConfig(configPath)
	if err != nil {
		return err
	}
	var snapshot struct {
		Rules []struct {
			Type  string `json:"type"`
			Proxy string `json:"proxy"`
		} `json:"rules"`
	}
	if err := client.ReadJSON(ctx, "/rules", &snapshot); err != nil {
		return fmt.Errorf("read active Mihomo rules: %w", err)
	}
	if n := len(snapshot.Rules); n == 0 || !strings.EqualFold(snapshot.Rules[n-1].Type, "MATCH") || snapshot.Rules[n-1].Proxy != rules.TerminalDirect {
		return errors.New("active Mihomo rules must end with MATCH,DIRECT")
	}
	found := false
	for _, rule := range snapshot.Rules {
		if rule.Proxy == name {
			found = true
			break
		}
	}
	if found != enabled {
		return fmt.Errorf("active Mihomo rules do not match the requested state for %q", name)
	}
	return nil
}
