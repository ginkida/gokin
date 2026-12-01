package hooks

import (
	"bytes"
	"fmt"
	"strings"
	"unicode"
)

// ClaudeMainAgentSetting resolves the launch default from the settings sources
// authorized for this workspace, independently of hook execution.
func (m *Manager) ClaudeMainAgentSetting() (string, error) {
	return m.ClaudeMainAgentSettingWithFlag("")
}

func (m *Manager) ClaudeMainAgentSettingWithFlag(flagAgent string) (string, error) {
	if m == nil {
		return "", nil
	}
	m.claudeMu.Lock()
	defer m.claudeMu.Unlock()
	if !m.claudeConfigured {
		return "", nil
	}

	managed, _, err := managedSettingsSources(m.claudeManagedDir)
	if err != nil {
		return "", err
	}
	var roots []string
	// Only the launch project can select the main agent. Roots registered
	// later through SDK controls apply their own settings to their features.
	if m.claudeTrusted && m.claudeProjectDir != "" {
		roots = []string{m.claudeProjectDir}
	}
	ordinary := m.claudeOrdinarySettings(roots)
	sources := append(ordinary, managed...)

	totalBytes := 0
	for i := len(sources) - 1; i >= 0; i-- {
		if i < len(ordinary) && flagAgent != "" {
			return flagAgent, nil
		}
		path := sources[i].path
		data, err := readClaudeSettings(path)
		if err != nil {
			return "", err
		}
		totalBytes += len(data)
		if totalBytes > maxManagedSettingsBytes {
			return "", fmt.Errorf("Claude settings exceed 16 MiB in total")
		}
		if len(bytes.TrimSpace(data)) == 0 {
			continue
		}
		name, err := claudeAgentSetting(data)
		if err != nil {
			return "", fmt.Errorf("Claude settings %s: %w", path, err)
		}
		if name != "" {
			return name, nil
		}
	}
	return flagAgent, nil
}

func claudeAgentSetting(data []byte) (string, error) {
	settings, err := parseClaudeSettingsObject(data)
	if err != nil {
		return "", err
	}
	for i := 0; i < len(settings.Content); i += 2 {
		if settings.Content[i].Value != "agent" {
			continue
		}
		value := settings.Content[i+1]
		if value.Tag == "!!null" {
			return "", nil
		}
		if value.Tag != "!!str" || len(value.Value) > 256 || strings.IndexFunc(value.Value, unicode.IsControl) >= 0 {
			return "", fmt.Errorf("agent must be a bounded name string")
		}
		return strings.TrimSpace(value.Value), nil
	}
	return "", nil
}
