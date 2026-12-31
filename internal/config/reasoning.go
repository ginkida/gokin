package config

import (
	"fmt"
	"strings"
)

// AlwaysOnReasoning keeps K3 on the selected model. New K3 models reject
// disabled thinking and earlier K3 endpoints can silently route it to K2.
func AlwaysOnReasoning(provider, model string) bool {
	return provider == "glm" && GLMAlwaysOnReasoning(model) || provider == "kimi" && KimiK3(model)
}

func SupportsReasoningEffort(provider, model string) bool {
	return AlwaysOnReasoning(provider, model) || provider == "kimi" && strings.EqualFold(model, "kimi-for-coding")
}

// ConfiguredEffort distinguishes the provider default from an explicit auto.
// Kimi Code invalidates the cached prefix when effort changes. Keep a stable
// level unless the user asks for per-turn adaptation or a numeric budget.
func (m ModelConfig) ConfiguredEffort(provider, model string) string {
	effort := strings.ToLower(strings.TrimSpace(m.ReasoningEffort))
	if effort == "" && provider == "kimi" && KimiK3(model) {
		if ResolveThinkingMode(m.ThinkingMode) == ThinkingModeOff {
			return "low"
		}
		if m.ThinkingBudget <= 0 {
			return "high"
		}
	}
	return effort
}

// EffortForBudget translates the router's token budgets to the provider's
// supported effort levels. Zero means lightweight reasoning, never disabled.
func EffortForBudget(budget int32) string {
	if budget <= 2048 {
		return "low"
	}
	if budget <= 8192 {
		return "high"
	}
	return "max"
}

// ValidateReasoningEffort catches unsupported values before an API request.
// Empty/auto lets the router and sub-agent policies choose per request.
func ValidateReasoningEffort(effort string) error {
	switch strings.ToLower(strings.TrimSpace(effort)) {
	case "", "auto", "low", "high", "max":
		return nil
	default:
		return fmt.Errorf("invalid model.reasoning_effort %q: expected auto, low, high, or max", effort)
	}
}
