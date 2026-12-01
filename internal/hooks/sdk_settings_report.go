package hooks

import (
	"bytes"
	"fmt"
	"path/filepath"

	"gokin/internal/claudesources"
)

type SDKSettingsReadError struct {
	Path    string `json:"path"`
	Message string `json:"message"`
}

// SDKFileSettings snapshots the workspace's selected settings-file tiers.
// Unsupported fields and transport credentials stay outside the projection.
func (m *Manager) SDKFileSettings() (ordinary []claudesources.SettingsSource, policy claudesources.SettingsFields, failures []SDKSettingsReadError) {
	if m == nil {
		return nil, nil, nil
	}
	m.claudeMu.Lock()
	if !m.claudeConfigured {
		m.claudeMu.Unlock()
		return nil, nil, nil
	}
	managedDir := m.claudeManagedDir
	var roots []string
	if m.claudeTrusted && m.claudeProjectDir != "" {
		roots = []string{m.claudeProjectDir}
	}
	sources := m.claudeOrdinarySettings(roots)
	var projectStylePath string
	var stylePaths []string
	if !m.claudeTrusted && m.claudeProjectDir != "" {
		if canonical, err := filepath.EvalSymlinks(m.claudeProjectDir); err == nil {
			if m.claudeSettingSources.Includes(claudesources.Project) {
				projectStylePath = filepath.Join(canonical, ".claude", "settings.json")
			}
			if m.claudeSettingSources.Includes(claudesources.Local) {
				stylePaths = claudesources.LocalSettingsPaths(canonical)
			}
		}
	}
	m.claudeMu.Unlock()

	managed, _, err := managedSettingsSources(managedDir)
	if err != nil {
		failures = append(failures, SDKSettingsReadError{Message: "Managed settings could not be read"})
	}
	readBytes := 0
	for _, source := range append(sources, managed...) {
		data, err := readClaudeSettings(source.path)
		if err == nil && len(bytes.TrimSpace(data)) == 0 {
			continue
		}
		readBytes += len(data)
		if readBytes > maxManagedSettingsBytes {
			failures = append(failures, SDKSettingsReadError{Message: "Claude settings exceed 16 MiB in total"})
			break
		}
		var fields claudesources.SettingsFields
		if err == nil {
			fields, err = inspectSDKFileSettings(data, source.managed)
		}
		if err != nil {
			failures = append(failures, SDKSettingsReadError{Message: "Claude settings could not be read or validated"})
			continue
		}
		if len(fields) == 0 {
			continue
		}
		if source.managed {
			policy = claudesources.MergeManagedSettingsReport(policy, fields)
			continue
		}
		tier := "projectSettings"
		switch source.provenance {
		case "claude:user":
			tier = "userSettings"
		case "claude:local":
			tier = "localSettings"
		}
		if tier != "userSettings" {
			delete(fields, "modelSettings")
		}
		if len(fields) == 0 {
			continue
		}
		if last := len(ordinary) - 1; last >= 0 && ordinary[last].Source == tier {
			ordinary[last].Settings = claudesources.MergeSettingsReport(ordinary[last].Settings, fields)
		} else {
			ordinary = append(ordinary, claudesources.SettingsSource{Source: tier, Settings: fields})
		}
	}
	if style := claudesources.ReadLocalStyleField(projectStylePath); len(style) > 0 {
		ordinary = append(ordinary, claudesources.SettingsSource{Source: "projectSettings", Settings: style})
	}
	var style claudesources.SettingsFields
	for _, path := range stylePaths {
		if fields := claudesources.ReadLocalStyleField(path); len(fields) > 0 {
			style = fields
		}
	}
	if len(style) > 0 {
		ordinary = append(ordinary, claudesources.SettingsSource{Source: "localSettings", Settings: style})
	}
	return ordinary, policy, failures
}

func inspectSDKFileSettings(data []byte, managed bool) (claudesources.SettingsFields, error) {
	parsed, err := settingsFields(data, managed)
	if err != nil {
		return nil, err
	}
	if managed {
		if err := mergeManagedHookDefinitions([]claudeSettingsSource{{managed: true, fields: parsed}}); err != nil {
			return nil, err
		}
	} else if parsed.hooks != nil && parsed.hooks.Tag != "!!null" {
		if _, err := parseClaudeHooks(*parsed.hooks, 256, true); err != nil {
			return nil, fmt.Errorf("invalid hook declaration: %w", err)
		}
	}
	if _, err := claudeAgentSetting(data); err != nil {
		return nil, err
	}
	fields, err := claudesources.InspectFileSettings(data)
	if !managed {
		delete(fields, "allowManagedHooksOnly")
	} else {
		delete(fields, "modelSettings")
	}
	return fields, err
}
