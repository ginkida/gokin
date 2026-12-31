package app

import (
	"gokin/internal/config"
)

func (a *App) applyHeadlessThinking(message string) {
	if a.taskRouter == nil || a.client == nil || a.config == nil ||
		!config.AlwaysOnReasoning(runtimeProviderForConfig(a.config), a.turnPrimaryModel()) ||
		a.config.Model.ThinkingBudget > 0 {
		return
	}
	effort := a.config.Model.ConfiguredEffort(runtimeProviderForConfig(a.config), a.turnPrimaryModel())
	if effort != "" && effort != "auto" {
		return
	}
	budget := a.taskRouter.ThinkingBudgetFor(message)
	a.client.SetThinkingBudget(budget)
	a.journalEvent("thinking_policy", map[string]any{
		"mode": "auto", "budget": budget, "effort": config.EffortForBudget(budget),
	})
}
