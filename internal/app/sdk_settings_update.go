package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"gokin/internal/claudesources"
	"gokin/internal/fileutil"
	"gokin/internal/mcp"
	"gokin/internal/plugins"
)

func (a *App) setOutputStyle(style string) {
	a.runSystemPromptMu.Lock()
	a.runOutputStyle = style
	a.runSystemPromptMu.Unlock()
}

func (a *App) sdkOutputStyle() string {
	a.runSystemPromptMu.RLock()
	defer a.runSystemPromptMu.RUnlock()
	if a.runOutputStyle == "" {
		return "default"
	}
	return a.runOutputStyle
}

func (a *App) sdkUpdateSettings(ctx context.Context, rawSource, rawSettings json.RawMessage) (map[string]any, error) {
	if !mcp.IsLocalSDKMCPControl(ctx) {
		return nil, fmt.Errorf("updateSettings requires a local SDK connection")
	}
	var source string
	_ = json.Unmarshal(rawSource, &source)
	var scope, key string
	switch source {
	case "localSettings":
		scope, key = "local", "outputStyle"
	case "userSettings":
		scope, key = "user", "effortLevel"
	default:
		return nil, fmt.Errorf("updateSettings requires localSettings or userSettings")
	}
	var settings map[string]json.RawMessage
	var value *string
	if json.Unmarshal(rawSettings, &settings) != nil || len(settings) != 1 ||
		json.Unmarshal(settings[key], &value) != nil || value == nil {
		return nil, fmt.Errorf("updateSettings accepts only a string %s in %s", key, source)
	}
	if scope == "user" {
		*value = strings.ToLower(*value)
		if _, err := claudesources.NativeFlagEffort(*value); err != nil {
			return nil, err
		}
	}

	a.sdkSettingsUpdateMu.Lock()
	defer a.sdkSettingsUpdateMu.Unlock()
	a.mu.Lock()
	if a.config == nil || a.config.Bare || a.client == nil || a.hooksManager == nil || a.shuttingDown {
		a.mu.Unlock()
		return nil, fmt.Errorf("settings file updates require an active session with filesystem settings")
	}
	hookManager, workDir := a.hooksManager, a.workDir
	model := a.sdkRequestedModel
	if model == "" {
		model = a.sdkTurnModel
	}
	if model == "" {
		model = a.client.GetModel()
	}
	a.mu.Unlock()
	sources := hookManager.ClaudeSettingSources()
	if !sources.IncludesName(scope) {
		return nil, fmt.Errorf("%s is excluded by settingSources", source)
	}
	if scope == "user" && *value == "max" {
		return map[string]any{}, nil
	}
	userDir, managedDir := hookManager.ClaudeSettingsDirectories()
	if userDir == "" {
		return nil, fmt.Errorf("the user settings directory is unavailable")
	}
	manager, err := plugins.NewManager(plugins.Options{
		UserDir: userDir, WorkDir: workDir, ManagedDir: managedDir, SettingSources: sources,
	})
	if err != nil {
		return nil, err
	}
	err = manager.UpdateSDKPreference(ctx, scope, model, *value)
	if scope == "local" && (err == nil || errors.Is(err, fileutil.ErrAtomicWriteCommitUncertain)) {
		style := *value
		_, policy, _ := hookManager.SDKFileSettings()
		_ = json.Unmarshal(policy["outputStyle"], &style)
		a.setOutputStyle(style)
	}
	return map[string]any{}, err
}
