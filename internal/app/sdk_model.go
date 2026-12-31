package app

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"strings"

	"gokin/internal/claudesources"
	"gokin/internal/client"
	"gokin/internal/config"
	appcontext "gokin/internal/context"
	"gokin/internal/hooks"
	"gokin/internal/permission"
	"gokin/internal/router"
)

func (a *App) applySDKFlagSettings(ctx context.Context, raw json.RawMessage) (map[string]any, error) {
	settings, err := claudesources.ParseFlagSettings(raw, true)
	if err != nil {
		return nil, err
	}
	flagHooks, err := hooks.PrepareClaudeFlagHooks(settings.Hooks)
	if err != nil {
		return nil, err
	}
	var pending *permission.RunToolRules
	if settings.PermissionsSet {
		// defaultMode is a launch default. The SDK's setPermissionMode
		// operation owns changes to the running session's permission mode.
		rules, err := permission.CanonicalizeRunToolRules(permission.RunToolRules{
			Allow: settings.Permissions.Allow,
			Ask:   settings.Permissions.Ask,
			Deny:  settings.Permissions.Deny,
		})
		if err != nil {
			return nil, err
		}
		pending = &rules
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := a.initSDKModelLocked(); err != nil {
		return nil, err
	}
	if pending != nil && a.permManager == nil {
		return nil, fmt.Errorf("permission settings require an active permission manager")
	}
	if flagHooks != nil {
		if a.hooksManager == nil {
			return nil, fmt.Errorf("hook settings require an active hooks manager")
		}
		if err := a.hooksManager.ValidateSDKFlagHooks(flagHooks); err != nil {
			return nil, err
		}
	}
	provider := runtimeProviderForConfig(a.config)
	model, effort := a.sdkRequestedModel, a.sdkFlagEffort
	if settings.ModelSet {
		model = a.sdkFlagModelDefault
		if model == "" {
			model = a.sdkDefaultModel
		}
		if settings.Model != nil {
			model, err = claudesources.ResolveFlagModel(provider, model, *settings.Model)
			if err != nil {
				return nil, err
			}
		}
	}
	if settings.EffortLevelSet {
		effort = "auto"
		if settings.EffortLevel != nil {
			if !config.SupportsReasoningEffort(provider, model) {
				return nil, fmt.Errorf("effortLevel is unavailable for model %q", model)
			}
			effort = *settings.EffortLevel
		}
	}
	a.sdkRequestedModel, a.sdkFlagEffort = model, effort
	if pending != nil {
		a.sdkPendingToolRules = pending
	}
	if flagHooks != nil {
		a.hooksManager.SetSDKFlagHooks(flagHooks)
	}
	if a.sdkLiveSettings == nil {
		a.sdkLiveSettings = make(claudesources.SettingsFields)
	}
	maps.Copy(a.sdkLiveSettings, settings.ReportFields())
	return map[string]any{}, nil
}

func (a *App) applySDKTurnToolRulesLocked() {
	if a.sdkPendingToolRules != nil {
		a.permManager.SetSDKToolRules(*a.sdkPendingToolRules)
		a.sdkCommittedPermissionSettings = a.sdkLiveSettings["permissions"]
		a.sdkPendingToolRules = nil
	}
}

func (a *App) initSDKModelLocked() error {
	if a.config == nil || a.client == nil || a.shuttingDown {
		return fmt.Errorf("model selection requires an active application client")
	}
	if a.sdkDefaultModel == "" {
		a.sdkDefaultModel = a.config.Model.Name
		if a.sdkDefaultModel == "" {
			a.sdkDefaultModel = a.client.GetModel()
		}
		a.sdkTurnModel = a.sdkDefaultModel
		a.sdkRequestedModel = a.sdkDefaultModel
	}
	return nil
}

func (a *App) turnPrimaryModel() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.sdkTurnModel != "" {
		return a.sdkTurnModel
	}
	return a.config.Model.Name
}

func (a *App) setSDKModel(ctx context.Context, raw json.RawMessage) (map[string]any, error) {
	var selection *string
	if len(raw) > 0 && json.Unmarshal(raw, &selection) != nil {
		return nil, fmt.Errorf("set_model requires a model string or null")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := a.initSDKModelLocked(); err != nil {
		return nil, err
	}
	model := a.sdkDefaultModel
	if selection != nil && !strings.EqualFold(*selection, "default") {
		provider := runtimeProviderForConfig(a.config)
		var err error
		model, err = config.ResolveModelAlias(provider, a.sdkDefaultModel, *selection)
		if err != nil {
			return nil, err
		}
		if err := config.ValidateModelSelection(provider, a.sdkDefaultModel, model); err != nil {
			return nil, err
		}
	}
	a.sdkRequestedModel = model
	return map[string]any{}, nil
}

// Model controls can arrive while an SDK tool callback has suspended the model
// loop. The next foreground turn installs the selection before any requests run.
func (a *App) applySDKTurnModel(ctx context.Context) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := a.initSDKModelLocked(); err != nil {
		return err
	}
	model := a.sdkRequestedModel
	effort := a.sdkFlagEffort
	if effort == "" {
		effort = a.mainAgentEffort
	}
	if model == a.sdkTurnModel && effort == a.sdkTurnEffort {
		return nil
	}
	return a.installTurnModelLocked(ctx, model, effort)
}

// installTurnModelLocked rebinds all foreground and delegated model consumers.
func (a *App) installTurnModelLocked(ctx context.Context, model, effort string) error {
	cfg := a.config.Clone()
	if effort != "" && config.SupportsReasoningEffort(runtimeProviderForConfig(cfg), model) {
		cfg.Model.ReasoningEffort = effort
	}
	provider := runtimeProviderForConfig(cfg)
	cfg.Model.Provider = provider
	next, err := client.NewClient(ctx, cfg, model)
	if err != nil {
		return fmt.Errorf("select model %q: %w", model, err)
	}
	if err := ctx.Err(); err != nil {
		_ = next.Close()
		return err
	}
	attachStatusCallback(next, &appStatusCallback{app: a})
	if a.rateLimiter != nil {
		next.SetRateLimiter(a.rateLimiter)
	}
	next.SetTools(a.planModeToolsLocked(a.planningModeEnabled))
	a.applySystemInstruction(next, a.session.GetSystemInstruction(), false)
	next.SetTurnContext(a.turnContextContent())
	previous := a.client
	a.setClientLocked(next)
	a.sdkTurnModel = model
	a.sdkTurnEffort = effort
	cfg.Model.Name = model

	capability := router.InferModelCapability(provider, model)
	if a.executor != nil {
		a.executor.SetClient(next)
		a.executor.SetMaxInputTokens(effectiveMaxInputTokens(cfg))
		threshold := cfg.Tools.SmartValidation.SelfReviewThreshold
		if cfg.Bare {
			threshold = 0
		}
		if threshold > 2 && (capability.SelfReviewBoost || cfg.Model.ForceWeakOptimizations) {
			threshold = 2
		}
		a.executor.SetSelfReviewThreshold(threshold)
	}
	if a.agentRunner != nil {
		a.agentRunner.SetClient(next)
		a.agentRunner.SetWeakModelMode(capability.Tier < router.CapabilityStrong || cfg.Model.ForceWeakOptimizations)
	}
	if a.contextManager != nil {
		a.contextManager.SetClient(next)
	}
	if a.taskRouter != nil {
		a.taskRouter.SetClient(next)
		a.taskRouter.SetModelCapability(capability)
	}
	if a.sessionMemory != nil {
		a.sessionMemory.SetSummarizer(appcontext.NewClientSessionSummarizer(next))
	}
	a.safeGo("close-old-client-after-sdk-model-selection", func() { _ = previous.Close() })
	return nil
}
