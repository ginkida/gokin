package app

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"gokin/internal/mcp"
	"gokin/internal/permission"
)

type sdkPermissionLaunch struct {
	cwd   string
	dirs  []string
	rules permission.RunToolRules
}

func (a *App) ConfigureSDKPermissionListing(allow, deny, dirs []string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sdkPermissionLaunch = sdkPermissionLaunch{
		cwd: a.workDir, dirs: slices.Clone(dirs),
		rules: permission.RunToolRules{Allow: slices.Clone(allow), Deny: slices.Clone(deny)},
	}
}

type sdkPermissionDescription struct {
	Prefix   string `json:"prefix"`
	Emphasis string `json:"emphasis,omitempty"`
	Suffix   string `json:"suffix,omitempty"`
}

type sdkPermissionRow struct {
	Behavior    string                    `json:"behavior"`
	Source      string                    `json:"source"`
	Rule        string                    `json:"rule"`
	Editability string                    `json:"editability"`
	Description *sdkPermissionDescription `json:"description,omitempty"`
	NotInEffect bool                      `json:"notInEffect,omitempty"`
}

type sdkPermissionDirectory struct {
	Path   string `json:"path"`
	Source string `json:"source"`
}

type sdkPermissionState struct {
	Rules                []sdkPermissionRow               `json:"rules"`
	WorkspaceDirectories []sdkPermissionDirectory         `json:"workspaceDirectories"`
	OriginalCwd          string                           `json:"originalCwd"`
	ManagedOnly          bool                             `json:"managedOnly"`
	Withheld             bool                             `json:"withheld,omitempty"`
	Errors               []permission.FileToolPolicyError `json:"errors,omitempty"`
}

func (a *App) listSDKPermissionRules(ctx context.Context) (map[string]any, error) {
	a.mu.Lock()
	if a.config == nil || a.permManager == nil || a.shuttingDown {
		a.mu.Unlock()
		return nil, fmt.Errorf("permission listing requires an active session")
	}
	launch := a.sdkPermissionLaunch
	flags, live := a.sdkLaunchSettings["permissions"], a.sdkCommittedPermissionSettings
	committed := a.permManager.RunToolRulesSnapshot()
	filePolicy := a.permManager.FileToolPolicySnapshot()
	configDirs := slices.Clone(a.config.Tools.AllowedDirs)
	allowInput := slices.Clone(a.toolCapabilityAllowInput)
	registry := a.registry
	mcpManager := a.mcpManager
	if launch.cwd == "" {
		launch.cwd = a.workDir
	}
	a.mu.Unlock()

	state := sdkPermissionState{
		Rules: []sdkPermissionRow{}, WorkspaceDirectories: []sdkPermissionDirectory{},
		OriginalCwd: launch.cwd,
		ManagedOnly: filePolicy.ManagedOnly, Errors: filePolicy.Errors,
	}
	var flagRules, liveRules permission.RunToolRules
	_ = json.Unmarshal(flags, &flagRules)
	_ = json.Unmarshal(live, &liveRules)
	mcpRules := mcpManager.SDKPermissionRules(ctx)
	lists := []struct {
		behavior                string
		active, flag, live, cli []string
	}{
		{"allow", committed.Allow, flagRules.Allow, liveRules.Allow, launch.rules.Allow},
		{"ask", committed.Ask, flagRules.Ask, liveRules.Ask, launch.rules.Ask},
		{"deny", committed.Deny, flagRules.Deny, liveRules.Deny, launch.rules.Deny},
	}
	for _, list := range lists {
		seenFileRules := make(map[[2]string]bool)
		for _, fileRule := range filePolicy.Rules {
			key := [2]string{fileRule.Source, fileRule.Raw}
			if string(fileRule.Behavior) != list.behavior || seenFileRules[key] {
				continue
			}
			seenFileRules[key] = true
			inEffect := filePolicy.InEffect(fileRule)
			editability := "readonly"
			if fileRule.Source != "policySettings" && inEffect {
				editability = "persistent"
			}
			if fileRule.Source == "session" && inEffect {
				editability = "session"
			}
			state.addRule(list.behavior, fileRule.Source, editability, fileRule.Raw)
			state.Rules[len(state.Rules)-1].NotInEffect = !inEffect
		}
		covered := make(map[string]bool)
		appendRows := func(source, editability string, rules []string) {
			seen := make(map[string]bool)
			for _, raw := range rules {
				canonical, err := permission.CanonicalizeTemporaryToolDenies([]string{raw})
				if err != nil || len(canonical) != 1 || seen[raw] || !slices.Contains(list.active, canonical[0]) {
					continue
				}
				seen[raw], covered[canonical[0]] = true, true
				state.addRule(list.behavior, source, editability, raw)
			}
		}
		appendRows("flagSettings", "readonly", slices.Concat(list.flag, list.live))
		appendRows("cliArg", "session", list.cli)
		for _, rule := range list.active {
			if !covered[rule] {
				covered[rule] = true
				name, suffix, scoped := strings.Cut(rule, "(")
				label := a.sdkCanonicalToolName(name)
				if scoped {
					label += "(" + suffix
				}
				state.addRule(list.behavior, "session", "session", label)
			}
		}
		for _, rule := range mcpRules {
			if rule.Behavior == list.behavior {
				state.addRule(rule.Behavior, "mcpServerPolicy", "readonly", rule.Tool)
			}
		}
	}
	if allowInput != nil && registry != nil {
		seen := make(map[string]bool)
		for _, name := range registry.Names() {
			if !slices.Contains(allowInput, name) {
				label := a.sdkCanonicalToolName(name)
				if !seen[label] {
					seen[label] = true
					state.addRule("deny", "toolsNarrowing", "readonly", label)
				}
			}
		}
	}
	if mcp.IsLocalSDKMCPControl(ctx) {
		sessionDirs := a.activeSessionGrantedDirs()
		seen := map[string]bool{launch.cwd: true}
		addDirs := func(source string, dirs []string) {
			for _, dir := range dirs {
				if !seen[dir] {
					seen[dir] = true
					state.WorkspaceDirectories = append(state.WorkspaceDirectories, sdkPermissionDirectory{dir, source})
				}
			}
		}
		for _, dir := range launch.dirs {
			if slices.Contains(configDirs, dir) {
				addDirs("cliArg", []string{dir})
			}
		}
		addDirs("gokinConfig", configDirs)
		addDirs("session", sessionDirs)
	} else {
		state.withhold()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return map[string]any{"state": state}, nil
}

func (s *sdkPermissionState) addRule(behavior, source, editability, rule string) {
	row := sdkPermissionRow{Behavior: behavior, Source: source, Rule: rule, Editability: editability}
	name, content, hasScope := strings.Cut(rule, "(")
	if !hasScope {
		row.Description = &sdkPermissionDescription{Prefix: "Any use of the ", Emphasis: name, Suffix: " tool"}
	} else if strings.EqualFold(name, "bash") {
		if command, ok := strings.CutSuffix(content, ":*)"); ok && command != "" {
			row.Description = &sdkPermissionDescription{Prefix: "Any Bash command starting with ", Emphasis: command}
		}
	}
	s.Rules = append(s.Rules, row)
}

func (s *sdkPermissionState) withhold() {
	s.Withheld = true
	s.OriginalCwd = ""
	s.Rules = slices.DeleteFunc(s.Rules, func(rule sdkPermissionRow) bool {
		switch rule.Source {
		case "userSettings", "projectSettings", "localSettings", "policySettings", "flagSettings", "mcpServerPolicy":
			return false
		default:
			return true
		}
	})
	for i := range s.Errors {
		s.Errors[i].Path = ""
	}
	for index := range s.Rules {
		row := &s.Rules[index]
		if name, _, scoped := strings.Cut(row.Rule, "("); scoped {
			row.Rule = name + "(withheld)"
			row.Description = nil
		}
	}
}
