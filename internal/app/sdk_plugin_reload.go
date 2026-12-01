package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
)

// ErrSDKPluginReloadBusy becomes an error_code in the SDK control response.
var ErrSDKPluginReloadBusy = errors.New("session is busy; retry plugin reload once idle")

func (a *App) reloadSDKPlugins(ctx context.Context, data json.RawMessage) (map[string]any, error) {
	var request struct {
		Hold       bool              `json:"hold_on_cache_impact"`
		RefuseBusy bool              `json:"refuse_if_busy"`
		Add        []json.RawMessage `json:"add_plugins"`
	}
	if err := json.Unmarshal(data, &request); err != nil {
		return nil, fmt.Errorf("invalid reload_plugins request")
	}
	if len(request.Add) != 0 {
		return nil, fmt.Errorf("adding plugin directories during SDK reload is unavailable")
	}
	a.sessionLeaseMu.Lock()
	defer a.sessionLeaseMu.Unlock()
	if request.RefuseBusy {
		a.mu.Lock()
		busy := a.processing || a.headlessRunActive
		a.mu.Unlock()
		if busy || a.sdkPluginBackgroundBusy() {
			return nil, ErrSDKPluginReloadBusy
		}
	}
	report := pluginReloadReport{hold: request.Hold}
	_, err := a.applyPluginReloadLocked(ctx, true, false, &report)
	if err != nil && !errors.Is(err, errPluginReloadCache) {
		return nil, err
	}
	selected, err := a.hooksManager.ClaudePlugins()
	if err != nil {
		return nil, err
	}
	plugins := make([]map[string]any, 0, len(selected))
	for _, plugin := range selected {
		entry := map[string]any{"name": plugin.Name, "path": plugin.Root(), "source": plugin.ID()}
		if plugin.ManifestVersion != "" {
			entry["version"] = plugin.ManifestVersion
		}
		plugins = append(plugins, entry)
	}
	catalog := a.sdkInitialization()
	result := map[string]any{
		"commands": catalog["commands"], "agents": catalog["agents"],
		"plugins": plugins, "mcpServers": a.sdkMCPStatus(ctx), "error_count": report.issues,
	}
	if request.Hold {
		result["held"] = report.impact != nil
		if report.impact != nil {
			result["cache_impact"] = report.impact
		}
	}
	return result, nil
}

func (a *App) sdkPluginBackgroundBusy() bool {
	if agents := a.GetAgentTaskRunner(); agents != nil {
		for _, task := range agents.ListTaskSummaries() {
			if task.Status == "running" || task.Status == "pending" {
				return true
			}
		}
	}
	if remote := a.GetRemoteTaskRunner(); remote != nil {
		for _, task := range remote.ListRemoteTasks() {
			if !task.Completed {
				return true
			}
		}
	}
	return false
}
