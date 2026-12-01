package app

import (
	"context"
	"encoding/json"
	"fmt"

	"gokin/internal/client"
	"gokin/internal/config"
)

// ConfigureSDKThinkingBudget captures the process's explicit launch budget.
func (a *App) ConfigureSDKThinkingBudget(budget *int32) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sdkInitialThinking = nil
	if budget != nil {
		value := *budget
		a.sdkInitialThinking = &value
	}
	a.sdkThinkingBudget = a.sdkInitialThinking
}

func (a *App) setSDKThinkingBudget(ctx context.Context, budgetJSON, displayJSON json.RawMessage) (map[string]any, error) {
	var budget *int32
	if len(budgetJSON) > 0 && (json.Unmarshal(budgetJSON, &budget) != nil || budget != nil && *budget < 0) {
		return nil, fmt.Errorf("max_thinking_tokens must be a nonnegative integer or null")
	}
	var display *string
	if len(displayJSON) > 0 && json.Unmarshal(displayJSON, &display) != nil {
		return nil, fmt.Errorf("thinking_display must be a string or null")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(budgetJSON) > 0 {
		if budget == nil {
			budget = a.sdkInitialThinking
		}
		a.sdkThinkingBudget = budget
	}
	// SDK output already omits private reasoning traces. A display mode that
	// requires a provider-generated summary cannot be synthesized here.
	if display != nil && *display != "omitted" {
		return nil, fmt.Errorf("thinking display %q is unavailable on this connection", *display)
	}
	return map[string]any{}, nil
}

func (a *App) withSDKThinkingBudget(ctx context.Context) context.Context {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.sdkThinkingBudget != nil {
		return client.ContextWithThinkingBudget(ctx, *a.sdkThinkingBudget)
	}
	// GLM-5.3 handles native "off" as its lowest automatic effort. An
	// explicitly selected effort can still override that default.
	if a.config != nil && config.ResolveThinkingMode(a.config.Model.ThinkingMode) == config.ThinkingModeOff &&
		!(runtimeProviderForConfig(a.config) == "glm" && config.GLMAlwaysOnReasoning(a.sdkTurnModel)) {
		return client.ContextWithThinkingBudget(ctx, 0)
	}
	return ctx
}
