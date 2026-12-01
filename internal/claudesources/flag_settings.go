package claudesources

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"unicode"

	"gokin/internal/config"
	"gokin/internal/fileutil"
	"gokin/internal/pluginpolicy"
)

func ResolveFlagModel(provider, current, selection string) (string, error) {
	selection = strings.TrimSpace(selection)
	if strings.EqualFold(selection, "default") {
		return current, nil
	}
	if provider == "glm" {
		switch strings.ToLower(selection) {
		case "sonnet", "opus":
			selection = config.GLMFlagshipModel
		}
	}
	resolved, err := config.ResolveModelAlias(provider, current, selection)
	if err != nil {
		return "", err
	}
	return resolved, config.ValidateModelSelection(provider, current, resolved)
}

const maxFlagSettingsBytes = 2 << 20

type FlagSettings struct {
	Agent             string
	Model             *string
	EffortLevel       *string
	ModelSet          bool
	EffortLevelSet    bool
	Permissions       FlagPermissions
	PermissionsSet    bool
	Hooks             json.RawMessage
	WorktreeBaseRef   WorktreeBaseRef
	SandboxEnabled    bool
	CleanupPeriodDays *int
	reportFields      SettingsFields
}

type FlagPermissions struct {
	Allow       []string `json:"allow"`
	Ask         []string `json:"ask"`
	Deny        []string `json:"deny"`
	DefaultMode string   `json:"defaultMode"`
}

func LoadFlagSettings(argument string) (FlagSettings, error) {
	value := strings.TrimSpace(argument)
	if value == "" {
		return FlagSettings{}, fmt.Errorf("--settings requires a JSON object or JSON file")
	}
	data := []byte(argument)
	if !strings.HasPrefix(value, "{") {
		var err error
		data, err = fileutil.ReadResolvedRegularFile(argument, maxFlagSettingsBytes)
		if err != nil {
			return FlagSettings{}, fmt.Errorf("read --settings: %w", err)
		}
	}
	settings, err := ParseFlagSettings(data, false)
	if err != nil {
		return FlagSettings{}, fmt.Errorf("--settings: %w", err)
	}
	return settings, nil
}

func ParseFlagSettings(data []byte, live bool) (FlagSettings, error) {
	var settings FlagSettings
	if len(data) > maxFlagSettingsBytes {
		return settings, fmt.Errorf("settings exceed 2 MiB")
	}
	data = bytes.TrimSpace(data)
	if len(data) == 0 || data[0] != '{' {
		return settings, fmt.Errorf("settings must be a JSON object")
	}
	if err := pluginpolicy.ValidateJSON(data); err != nil {
		return settings, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return settings, err
	}
	for name, value := range fields {
		var err error
		switch name {
		case "model":
			settings.ModelSet = true
			err = json.Unmarshal(value, &settings.Model)
			if err == nil && settings.Model != nil && strings.TrimSpace(*settings.Model) == "" {
				err = fmt.Errorf("expected a model name or null")
			}
		case "effortLevel":
			settings.EffortLevelSet = true
			err = json.Unmarshal(value, &settings.EffortLevel)
			if err == nil && settings.EffortLevel != nil {
				var effort string
				effort, err = NativeFlagEffort(*settings.EffortLevel)
				settings.EffortLevel = &effort
			}
		case "agent":
			if live {
				return FlagSettings{}, fmt.Errorf("changing agent through applyFlagSettings is not supported")
			}
			err = json.Unmarshal(value, &settings.Agent)
			if err == nil && (len(settings.Agent) > 256 || strings.IndexFunc(settings.Agent, unicode.IsControl) >= 0) {
				err = fmt.Errorf("expected a bounded agent name")
			}
			settings.Agent = strings.TrimSpace(settings.Agent)
		case "permissions":
			settings.PermissionsSet = true
			err = parseFlagPermissions(value, &settings.Permissions)
		case "hooks":
			settings.Hooks = value
		case "worktree":
			if live {
				return FlagSettings{}, fmt.Errorf("changing worktree through applyFlagSettings is not supported")
			}
			var worktree SettingsFields
			if err = json.Unmarshal(value, &worktree); err == nil {
				for name := range worktree {
					if name != "baseRef" {
						return FlagSettings{}, fmt.Errorf("unsupported worktree field %q", name)
					}
				}
				settings.WorktreeBaseRef, err = ParseWorktreeBaseRef(worktree["baseRef"])
			}
		case "sandbox":
			if live {
				return FlagSettings{}, fmt.Errorf("changing sandbox through applyFlagSettings is not supported")
			}
			var sandbox map[string]json.RawMessage
			if err = json.Unmarshal(value, &sandbox); err == nil {
				for key, raw := range sandbox {
					if key != "enabled" {
						return FlagSettings{}, fmt.Errorf("unsupported sandbox field %q", key)
					}
					err = json.Unmarshal(raw, &settings.SandboxEnabled)
				}
			}
		case "cleanupPeriodDays":
			if live {
				return FlagSettings{}, fmt.Errorf("changing cleanupPeriodDays through applyFlagSettings is not supported")
			}
			settings.CleanupPeriodDays, err = ParseCleanupPeriodDays(value)
		case "$schema":
			// Editor metadata.
		default:
			return FlagSettings{}, fmt.Errorf("unsupported flag setting %q", name)
		}
		if err != nil {
			return FlagSettings{}, fmt.Errorf("settings %s: %w", name, err)
		}
	}
	delete(fields, "$schema")
	settings.reportFields = projectSettingsFields(fields)
	return settings, nil
}

func ParseCleanupPeriodDays(data json.RawMessage) (*int, error) {
	if len(data) == 0 {
		return nil, nil
	}
	var days int
	if err := json.Unmarshal(data, &days); err != nil || days < 1 {
		return nil, fmt.Errorf("expected a whole number of at least one day")
	}
	return &days, nil
}

func (s FlagSettings) ReportFields() SettingsFields {
	return s.reportFields.Clone()
}

func parseFlagPermissions(data []byte, permissions *FlagPermissions) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	for name := range fields {
		switch name {
		case "allow", "ask", "deny", "defaultMode":
		default:
			return fmt.Errorf("unsupported field %q", name)
		}
	}
	return json.Unmarshal(data, permissions)
}

// NativeFlagEffort maps Claude's effort levels to Gokin's provider controls.
func NativeFlagEffort(effort string) (string, error) {
	switch effort {
	case "low", "high", "max":
		return effort, nil
	case "medium":
		return "high", nil
	case "xhigh":
		return "max", nil
	default:
		return "", fmt.Errorf("unsupported effort level %q", effort)
	}
}
