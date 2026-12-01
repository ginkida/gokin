package app

import (
	"fmt"

	"gokin/internal/chat"
	"gokin/internal/client"
	appcontext "gokin/internal/context"
)

func (a *App) observeSDKSessionUsage(lineage conversationLineage, event client.MessageEvent) {
	if event.Kind != "end" && event.Kind != "auxiliary_usage" || event.Response == nil || event.Model == "" {
		return
	}
	resp := event.Response
	_, output, _ := resolveTurnTokenUsage(resp.TotalInputTokens(), resp.OutputTokens, resp.CacheReadInputTokens, 0, resp.Text+resp.Thinking)
	knownCost := event.Provider == "ollama" || appcontext.HasKnownPricing(event.Model)
	cost := 0.0
	if knownCost && event.Provider != "ollama" {
		cost = appcontext.NewTokenCounter(nil, event.Model, nil).CalculateCostWithCache(resp.TotalInputTokens(), output, resp.CacheReadInputTokens)
	}
	limits := appcontext.GetModelLimits(event.Model)
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.session.GetID() != lineage.sessionID || a.recoveryEpoch.Load() != lineage.epoch {
		return
	}
	basis := "unknown"
	if knownCost {
		basis = "list"
	}
	a.session.AddSDKModelUsage(lineage.sessionID, event.Model, chat.SDKModelUsage{
		CanonicalModel: event.Model, Provider: event.Provider,
		ContextWindow: limits.MaxInputTokens, MaxOutputTokens: limits.MaxOutputTokens,
		InputTokens: max(0, resp.InputTokens), OutputTokens: output,
		CacheReadInputTokens:     max(0, resp.CacheReadInputTokens),
		CacheCreationInputTokens: max(0, resp.CacheCreationInputTokens),
		CostUSD:                  cost, CostBasis: basis,
	}, event.Duration)
}

func (a *App) sdkGetUsage() (map[string]any, error) {
	if a.session == nil {
		return nil, fmt.Errorf("usage requires an active session")
	}
	snapshot := a.session.SDKUsage()
	return map[string]any{
		"session": map[string]any{
			"total_cost_usd": snapshot.CostUSD, "total_api_duration_ms": snapshot.APITime.Milliseconds(),
			"total_duration_ms": snapshot.DurationMS, "total_lines_added": 0, "total_lines_removed": 0,
			"model_usage": snapshot.Models,
		},
		"subscription_type": nil, "rate_limits_available": false, "rate_limits": nil, "behaviors": nil,
		"gokin": map[string]any{"cost_tracked": len(snapshot.Models) > 0 && !snapshot.Incomplete, "line_counts_available": false},
	}, nil
}
