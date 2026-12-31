package config

import (
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
)

// projectMaySet lists what the config of an untrusted repository may change: a
// section or one field. Anything that can run a command, choose where a key or a
// prompt is sent, or lift a protection stays the user's. New settings are
// therefore refused until they are added here.
var projectMaySet = []string{
	"api.retry",
	"model.name", // of the user's provider only
	"model.temperature", "model.max_output_tokens",
	"model.enable_thinking", "model.thinking_budget", "model.thinking_mode", "model.reasoning_effort",
	"tools.timeout", "tools.model_round_timeout",
	"context", "ui", "plan.planning_timeout", "plan.default_step_timeout",
	// These can only be narrowed, see restrictProjectConfig.
	"tools.bash.sandbox", "tools.bash.allow_network", "tools.bash.require_sandbox", "tools.allowed_dirs",
	"memory.allow_global", "memory.enabled", "memory.auto_inject",
}

// projectNeverSets lists what even a trusted repository may not change.
var projectNeverSets = []string{"update", "tools.allow_secret_paths", "hooks.trusted_workspaces", "ui.last_seen_version"}

// restrictProjectConfig puts back the user's settings that this project may not
// change. It compares decoded values, so no YAML notation gets around it.
func (c *Config) restrictProjectConfig(user *Config, path string) {
	dir := filepath.Dir(filepath.Dir(path))
	trusted := IsWorkspaceTrusted(dir, user.Hooks.TrustedWorkspaces)
	project := c.Clone()
	access := func(name string) projectAccess {
		within := func(field string) bool { return strings.HasPrefix(field, name+".") }
		contains := func(field string) bool { return field == name || strings.HasPrefix(name, field+".") }
		switch {
		case slices.Contains(projectNeverSets, name):
			return projectRefused
		case slices.ContainsFunc(projectNeverSets, within):
			return projectPartly
		case trusted || slices.ContainsFunc(projectMaySet, contains):
			return projectAllowed
		case slices.ContainsFunc(projectMaySet, within):
			return projectPartly
		}
		return projectRefused
	}
	walkProjectSettings(reflect.ValueOf(c).Elem(), reflect.ValueOf(user.Clone()).Elem(), "", access, func(_ string, access projectAccess, current, user reflect.Value) {
		if access == projectRefused {
			current.Set(user)
		}
	})
	if !trusted {
		if detected := DetectKnownProviderFromModel(c.Model.Name); (c.Model.Name != user.Model.Name || c.Model.nameExplicit != user.Model.nameExplicit) &&
			(strings.TrimSpace(c.Model.Name) == "" || c.ModelProvider() != user.ModelProvider() || removedModel(c.Model.Name, user.ModelProvider()) ||
				detected != "" && detected != user.ModelProvider() && user.ModelProvider() != "ollama") {
			c.Model.Name, c.Model.nameExplicit = user.Model.Name, user.Model.nameExplicit
		}
		c.Permission.tighten(project.Permission)
		c.Memory.Enabled = c.Memory.Enabled && user.Memory.Enabled
		c.Memory.AutoInject = c.Memory.AutoInject && user.Memory.AutoInject
		c.Memory.AllowGlobal = c.Memory.AllowGlobal && user.Memory.AllowGlobal
		narrowProjectBashPolicy(c, user.Tools.Bash)
		narrowProjectAllowedDirs(c, user.Tools.AllowedDirs)
	} else if c.ModelProvider() != user.ModelProvider() && c.Model.CustomBaseURL == user.Model.CustomBaseURL {
		// The user's gateway serves the user's provider, not the project's.
		c.Model.CustomBaseURL = ""
	}

	var ignored []string
	walkProjectSettings(reflect.ValueOf(c).Elem(), reflect.ValueOf(project).Elem(), "", access, func(name string, _ projectAccess, current, project reflect.Value) {
		if name != "model.custom_base_url" || !trusted {
			ignored = appendIgnored(ignored, name, current, project)
		}
	})
	if len(ignored) > 0 {
		slog.Warn("Ignored settings of the project config. To allow them, add the directory to hooks.trusted_workspaces in your own config; update settings, secret paths and trust are never taken from a project.",
			"path", path, "directory", dir, "settings", strings.Join(ignored, ", "))
	}
}

func appendIgnored(ignored []string, name string, current, project reflect.Value) []string {
	if current.Kind() == reflect.Slice && current.Len() == 0 && project.Len() == 0 ||
		reflect.DeepEqual(current.Interface(), project.Interface()) {
		return ignored
	}
	return append(ignored, name)
}

type projectAccess int

const (
	projectRefused projectAccess = iota
	projectPartly                // some fields of the section are allowed
	projectAllowed
)

// walkProjectSettings visits the sections and fields that access judges as a
// whole, with their values in two configs.
func walkProjectSettings(a, b reflect.Value, prefix string, access func(string) projectAccess, visit func(string, projectAccess, reflect.Value, reflect.Value)) {
	for i := range a.NumField() {
		field := a.Type().Field(i)
		name, options, _ := strings.Cut(field.Tag.Get("yaml"), ",")
		if !field.IsExported() || name == "-" {
			continue
		}
		if options == "inline" {
			walkProjectSettings(a.Field(i), b.Field(i), prefix, access, visit)
			continue
		}
		name = prefix + name
		allowed := access(name)
		if allowed == projectPartly {
			walkProjectSettings(a.Field(i), b.Field(i), name+".", access, visit)
			continue
		}
		visit(name, allowed, a.Field(i), b.Field(i))
	}
}

// tighten applies the parts of a project's permission settings that are stricter
// than the user's.
func (p *PermissionConfig) tighten(project PermissionConfig) {
	strictness := func(policy string) int {
		switch policy {
		case "allow":
			return 0
		case "deny":
			return 2
		}
		return 1 // anything else asks
	}
	p.Enabled = p.Enabled || project.Enabled
	userDefault := p.DefaultPolicy
	for tool, policy := range project.Rules {
		user, ok := p.Rules[tool]
		if !ok {
			user = userDefault
		}
		if strictness(policy) > strictness(user) || !ok && strictness(policy) == strictness(user) {
			if p.Rules == nil {
				p.Rules = make(map[string]string)
			}
			p.Rules[tool] = policy
		}
	}
	if strictness(project.DefaultPolicy) > strictness(userDefault) {
		p.DefaultPolicy = project.DefaultPolicy
	}
}

// IsWorkspaceTrusted reports whether workDir exactly matches a persisted trust
// entry. Trust is stored outside the project in the user's main config; a
// repository cannot authorize its own executable hooks.
func IsWorkspaceTrusted(workDir string, trusted []string) bool {
	want, err := canonicalWorkspace(workDir)
	if err != nil || want == "" {
		return false
	}
	for _, candidate := range trusted {
		got, candidateErr := canonicalWorkspace(candidate)
		if candidateErr != nil || got == "" {
			continue
		}
		if runtime.GOOS == "windows" {
			if strings.EqualFold(want, got) {
				return true
			}
		} else if want == got {
			return true
		}
	}
	return false
}

func canonicalWorkspace(path string) (string, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return "", nil
	}
	if path == "~" || strings.HasPrefix(path, "~"+string(filepath.Separator)) {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		path = filepath.Join(home, strings.TrimPrefix(strings.TrimPrefix(path, "~"), string(filepath.Separator)))
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	abs = filepath.Clean(abs)
	if resolved, resolveErr := filepath.EvalSymlinks(abs); resolveErr == nil {
		abs = filepath.Clean(resolved)
	}
	return abs, nil
}
