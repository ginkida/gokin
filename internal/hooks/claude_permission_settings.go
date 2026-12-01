package hooks

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"gokin/internal/fileutil"
	"gokin/internal/permission"
)

const maxFileToolRules = 4096

// ClaudeFileToolPolicy captures launch settings for permission checks and
// inspection. Runtime file edits never change this process's approvals.
func (m *Manager) ClaudeFileToolPolicy() (permission.FileToolPolicy, error) {
	var result permission.FileToolPolicy
	if m == nil {
		return result, nil
	}
	m.claudeMu.Lock()
	if !m.claudeConfigured {
		m.claudeMu.Unlock()
		return result, nil
	}
	cwd, managedDir := m.claudeProjectDir, m.claudeManagedDir
	var roots []string
	if m.claudeTrusted && cwd != "" {
		roots = []string{cwd}
	}
	ordinary := m.claudeOrdinarySettings(roots)
	m.claudeMu.Unlock()
	managed, _, err := managedSettingsSources(managedDir)
	if err != nil {
		return result, err
	}
	total := 0
	for _, file := range slices.Concat(managed, ordinary) {
		data, err := fileutil.ReadResolvedRegularFile(file.path, maxClaudeSettingsBytes)
		if errors.Is(err, os.ErrNotExist) || err == nil && len(bytes.TrimSpace(data)) == 0 {
			continue
		}
		total += len(data)
		if total > maxManagedSettingsBytes {
			return result, fmt.Errorf("permission settings exceed 16 MiB in total")
		}
		if err == nil {
			snapshot := permission.FileToolPolicy{ManagedOnly: result.ManagedOnly}
			err = readFileToolRules(&snapshot, data, file, cwd, managedDir)
			if err == nil {
				if len(result.Rules)+len(snapshot.Rules) > maxFileToolRules {
					return result, fmt.Errorf("permission settings exceed %d rules", maxFileToolRules)
				}
				result.Rules = append(result.Rules, snapshot.Rules...)
				result.Errors = append(result.Errors, snapshot.Errors...)
				result.ManagedOnly = snapshot.ManagedOnly
			}
		}
		if err != nil {
			if file.managed {
				return result, fmt.Errorf("managed permissions in %s: %w", file.path, err)
			}
			result.Errors = append(result.Errors, permission.FileToolPolicyError{Path: file.path, Message: "Permission settings could not be read or validated"})
		}
	}
	return result, nil
}

func readFileToolRules(result *permission.FileToolPolicy, data []byte, file claudeSettingsSource, cwd, managedDir string) error {
	if _, err := parseClaudeSettingsObject(data); err != nil {
		return err
	}
	var settings struct {
		Permissions json.RawMessage `json:"permissions"`
		ManagedOnly json.RawMessage `json:"allowManagedPermissionRulesOnly"`
	}
	if err := json.Unmarshal(data, &settings); err != nil {
		return err
	}
	source, anchor := "projectSettings", cwd
	switch file.provenance {
	case "claude:user":
		source, anchor = "userSettings", filepath.Dir(file.path)
	case "claude:local":
		source = "localSettings"
	case "claude:managed":
		source, anchor = "policySettings", managedDir
		var managedOnly *bool
		if json.Unmarshal(settings.ManagedOnly, &managedOnly) != nil && settings.ManagedOnly != nil {
			result.ManagedOnly = true
		} else if managedOnly != nil {
			result.ManagedOnly = *managedOnly
		}
	}
	if settings.Permissions == nil {
		return nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(settings.Permissions, &fields); err != nil {
		return err
	}
	for _, behavior := range []permission.Level{permission.LevelAllow, permission.LevelAsk, permission.LevelDeny} {
		raw := fields[string(behavior)]
		if raw == nil {
			continue
		}
		var values []json.RawMessage
		if err := json.Unmarshal(raw, &values); err != nil {
			return fmt.Errorf("permissions.%s must be an array", behavior)
		}
		if len(values)+len(result.Rules) > maxFileToolRules {
			return fmt.Errorf("permission settings exceed %d rules", maxFileToolRules)
		}
		parsed := make([]permission.FileToolRule, 0, len(values))
		invalid := false
		for _, value := range values {
			var rule string
			if json.Unmarshal(value, &rule) != nil {
				invalid = true
				continue
			}
			entry, err := permission.NewFileToolRule(behavior, source, rule, anchor, file.path)
			if err != nil {
				invalid = true
				continue
			}
			parsed = append(parsed, entry)
		}
		if invalid {
			// A skipped exception must never leave a wider allow in effect.
			if file.managed && behavior != permission.LevelAllow {
				return fmt.Errorf("unsupported managed permissions.%s rule", behavior)
			}
			result.Errors = append(result.Errors, permission.FileToolPolicyError{Path: file.path, Message: "Permission list contains an unsupported rule"})
			if behavior == permission.LevelAllow {
				continue
			}
		}
		result.Rules = append(result.Rules, parsed...)
	}
	return nil
}
