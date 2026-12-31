package app

import (
	"context"
	"fmt"
	"maps"

	"gokin/internal/claudesources"
	"gokin/internal/client"
	"gokin/internal/config"
)

func (a *App) ConfigureSDKLaunchSettings(defaultModel string, settings claudesources.FlagSettings) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sdkFlagModelDefault = defaultModel
	a.sdkLaunchSettings = settings.ReportFields()
}

func (a *App) sdkGetSettings(ctx context.Context) (map[string]any, error) {
	a.mu.Lock()
	if a.config == nil || a.client == nil || a.shuttingDown {
		a.mu.Unlock()
		return nil, fmt.Errorf("settings require an active application client")
	}
	// Capture selected state together with the controls' committed overlay.
	startup, live := maps.Clone(a.sdkLaunchSettings), maps.Clone(a.sdkLiveSettings)
	manager := a.hooksManager
	activeModel := a.sdkTurnModel
	if activeModel == "" {
		activeModel = a.client.GetModel()
	}
	selectedModel := a.sdkRequestedModel
	if selectedModel == "" {
		selectedModel = activeModel
	}
	var selectedEffort any
	if config.SupportsReasoningEffort(runtimeProviderForConfig(a.config), selectedModel) {
		effort := a.sdkFlagEffort
		if effort == "" {
			effort = a.mainAgentEffort
		}
		if effort == "" {
			effort = a.config.Model.ConfiguredEffort(runtimeProviderForConfig(a.config), selectedModel)
		}
		switch {
		case a.sdkThinkingBudget != nil:
			selectedEffort = config.EffortForBudget(*a.sdkThinkingBudget)
		case effort != "" && effort != "auto":
			selectedEffort = effort
		case config.ResolveThinkingMode(a.config.Model.ThinkingMode) == config.ThinkingModeOff:
			selectedEffort = "low"
		case a.config.Model.ThinkingBudget > 0 && activeModel == selectedModel:
			if actual := client.EffectiveReasoningEffort(ctx, a.client); actual != "" && (a.sdkFlagEffort == "" || a.sdkFlagEffort == a.sdkTurnEffort) {
				selectedEffort = actual
			}
		}
	}
	pendingPermissions := a.sdkPendingToolRules != nil
	mode := a.permManager.SDKMode()
	runRules := a.permManager.RunToolRulesSnapshot()
	a.mu.Unlock()

	ordinary, policy, failures := manager.SDKFileSettings()
	sources := append([]claudesources.SettingsSource{}, ordinary...)
	if flags := claudesources.MergeSettingsReport(startup, live); len(flags) != 0 {
		sources = append(sources, claudesources.SettingsSource{Source: "flagSettings", Settings: flags})
	}
	if len(policy) != 0 {
		sources = append(sources, claudesources.SettingsSource{Source: "policySettings", Settings: policy})
	}
	effective := make(claudesources.SettingsFields)
	for _, source := range sources {
		effective = claudesources.MergeSettingsReport(effective, source.Settings)
	}
	result := map[string]any{
		"effective": effective, "sources": sources, "served_settings_state": "ineligible",
		"applied": map[string]any{"model": selectedModel, "effort": selectedEffort},
		"gokin": map[string]any{
			"active_model": activeModel, "permission_mode": mode, "permission_update_pending": pendingPermissions,
			"run_permissions": runRules,
		},
	}
	if len(failures) > 0 {
		result["errors"] = failures
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return result, nil
}
