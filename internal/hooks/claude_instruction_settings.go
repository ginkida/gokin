package hooks

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"

	"gokin/internal/claudesources"
)

type ClaudeInstructionMode string

const (
	ClaudeInstructionFallback    ClaudeInstructionMode = "claude-md-or-agents-md"
	ClaudeInstructionBoth        ClaudeInstructionMode = "claude-md-and-agents-md"
	ClaudeInstructionClaudeOnly  ClaudeInstructionMode = "claude-md"
	ClaudeInstructionManagedOnly ClaudeInstructionMode = "managed-only"
)

type ClaudeInstructionPolicy struct {
	Mode    ClaudeInstructionMode
	Exclude []string
	Paths   []string
}

const currentInstructionPlugin = "cc-plugin-agents-md@builtin"
const legacyInstructionPlugin = "agents-md@builtin"

func IsClaudeInstructionPlugin(id string) bool {
	return id == currentInstructionPlugin || id == legacyInstructionPlugin
}

// ReadClaudeInstructionPolicy reads the instruction settings independently
// of whether the runtime imports or executes ordinary hooks.
func ReadClaudeInstructionPolicy(workDir, userDir, managedDir string, selection claudesources.Selection) (ClaudeInstructionPolicy, error) {
	policy := ClaudeInstructionPolicy{Mode: ClaudeInstructionFallback}
	var sources []claudeSettingsSource
	if selection.Includes(claudesources.User) && userDir != "" {
		sources = append(sources, claudeSettingsSource{path: filepath.Join(userDir, "settings.json"), provenance: "claude:user"})
	}
	dir := filepath.Join(workDir, ".claude")
	if workDir != "" && selection.Includes(claudesources.Project) {
		sources = append(sources, claudeSettingsSource{path: filepath.Join(dir, "settings.json")})
	}
	if workDir != "" && selection.Includes(claudesources.Local) {
		for _, path := range claudesources.LocalSettingsPaths(workDir) {
			sources = append(sources, claudeSettingsSource{path: path})
		}
	}
	managed, _, failure := managedSettingsSources(managedDir)
	sources = append(sources, managed...)
	if managedDir != "" {
		policy.Paths = append(policy.Paths, filepath.Join(managedDir, "managed-settings.d"))
	}
	totalBytes := 0
	enabled := true
	for _, source := range sources {
		policy.Paths = append(policy.Paths, source.path)
		data, err := readClaudeSettings(source.path)
		if err != nil {
			failure = errors.Join(failure, err)
			continue
		}
		totalBytes += len(data)
		if totalBytes > maxManagedSettingsBytes {
			failure = errors.Join(failure, fmt.Errorf("instruction settings exceed 16 MiB in total"))
			break
		}
		if len(data) == 0 {
			continue
		}
		if _, err := parseClaudeSettingsObject(data); err != nil {
			failure = errors.Join(failure, fmt.Errorf("Claude settings %s: %w", source.path, err))
			continue
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(data, &fields); err != nil {
			failure = errors.Join(failure, err)
			continue
		}
		var excluded []string
		if json.Unmarshal(fields["claudeMdExcludes"], &excluded) == nil {
			for _, pattern := range excluded {
				if len(policy.Exclude) < 256 && len(pattern) <= 1024 {
					policy.Exclude = append(policy.Exclude, pattern)
				}
			}
		}
		if !source.managed && source.provenance != "claude:user" {
			continue
		}
		var configs map[string]struct {
			Options map[string]json.RawMessage `json:"options"`
		}
		if json.Unmarshal(fields["pluginConfigs"], &configs) == nil {
			for _, plugin := range []string{legacyInstructionPlugin, currentInstructionPlugin} {
				var mode ClaudeInstructionMode
				if json.Unmarshal(configs[plugin].Options["instructionFiles"], &mode) == nil {
					switch mode {
					case ClaudeInstructionFallback, ClaudeInstructionBoth, ClaudeInstructionClaudeOnly, ClaudeInstructionManagedOnly:
						policy.Mode = mode
					}
				}
			}
		}
		var plugins map[string]json.RawMessage
		if json.Unmarshal(fields["enabledPlugins"], &plugins) == nil {
			for _, plugin := range []string{legacyInstructionPlugin, currentInstructionPlugin} {
				var flag *bool
				if json.Unmarshal(plugins[plugin], &flag) == nil && flag != nil {
					enabled = *flag
				}
			}
		}
	}
	if !enabled && policy.Mode != ClaudeInstructionManagedOnly {
		policy.Mode = ClaudeInstructionClaudeOnly
	}
	return policy, failure
}
