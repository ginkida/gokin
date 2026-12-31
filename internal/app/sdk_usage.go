package app

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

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
	cost, knownCost := appcontext.UsageCost(event.Provider, event.Model, resp.TotalInputTokens(), output, resp.CacheReadInputTokens)
	limits := appcontext.GetProviderModelLimits(event.Provider, event.Model)
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.session.GetID() != lineage.sessionID || a.recoveryEpoch.Load() != lineage.epoch {
		return
	}
	if a.config != nil {
		if window := a.config.Context.InputWindow(event.Provider, event.Model); window > 0 {
			limits.MaxInputTokens = window
		}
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
		"session":           sdkUsageSession(snapshot),
		"subscription_type": nil, "rate_limits_available": false, "rate_limits": nil, "behaviors": nil,
		"gokin": map[string]any{"cost_tracked": tracksFullSDKUsage(snapshot), "line_counts_available": false},
	}, nil
}

func sdkUsageSession(snapshot chat.SDKSessionUsage) map[string]any {
	return map[string]any{
		"total_cost_usd": snapshot.CostUSD, "total_api_duration_ms": snapshot.APITime.Milliseconds(),
		"total_duration_ms": snapshot.DurationMS, "total_lines_added": 0, "total_lines_removed": 0,
		"model_usage": snapshot.Models,
	}
}

func tracksFullSDKUsage(snapshot chat.SDKSessionUsage) bool {
	return len(snapshot.Models) > 0 && !snapshot.Incomplete
}

func sdkUsageMarkdown(snapshot chat.SessionUsageReport) string {
	var text strings.Builder
	text.WriteString("## Session usage\n\n")
	if len(snapshot.Models) == 0 {
		text.WriteString("No model usage has been recorded.")
		return text.String()
	}
	fmt.Fprintf(&text, "**%d tokens** total, including %d input and %d output.\n\n", snapshot.TotalTokens, snapshot.InputTokens, snapshot.OutputTokens)
	switch {
	case snapshot.CostTracked:
		fmt.Fprintf(&text, "Estimated cost **$%.6f**.\n\n", snapshot.EstimatedUSD)
	case snapshot.EstimatedUSD > 0:
		fmt.Fprintf(&text, "Known estimated cost **$%.6f**. Some model costs are unavailable.\n\n", snapshot.EstimatedUSD)
	default:
		text.WriteString("Estimated cost unavailable.\n\n")
	}
	fmt.Fprintf(&text, "API time **%d ms**. Session turn time **%d ms**.\n\n", snapshot.APIDurationMS, snapshot.DurationMS)
	text.WriteString("| Model | Uncached input | Cache read | Cache creation | Output | Estimated USD |\n")
	text.WriteString("| --- | ---: | ---: | ---: | ---: | ---: |\n")
	for _, name := range slices.Sorted(maps.Keys(snapshot.Models)) {
		usage := snapshot.Models[name]
		name = strings.ReplaceAll(strings.Join(strings.Fields(name), " "), "|", "\\|")
		cost := fmt.Sprintf("%.6f", usage.CostUSD)
		if usage.CostBasis == "unknown" {
			cost = "unavailable"
		}
		fmt.Fprintf(&text, "| %s | %d | %d | %d | %d | %s |\n", name, usage.InputTokens,
			usage.CacheReadInputTokens, usage.CacheCreationInputTokens, usage.OutputTokens, cost)
	}
	return strings.TrimSuffix(text.String(), "\n")
}

// UsageReport implements the interactive /usage command.
func (a *App) UsageReport(ctx context.Context) (string, error) {
	text, _, err := a.headlessUsageReport(ctx, nil, "")
	return text, err
}

func (a *App) headlessUsageReport(ctx context.Context, presenter headlessOutputPresenter, sessionID string) (string, *chat.SessionUsageReport, error) {
	if err := ctx.Err(); err != nil {
		return "", nil, err
	}
	if a.session == nil {
		return "", nil, fmt.Errorf("usage requires an active session")
	}
	snapshot := a.session.SDKUsage()
	report := snapshot.Report(sessionID)
	text := sdkUsageMarkdown(report)
	if sdk, ok := presenter.(*sdkJSONPresenter); ok {
		text = sdk.emitLocalReport(a.clientSnapshot().GetModel(), text, "usage_report", map[string]any{
			"session": sdkUsageSession(snapshot), "rate_limits": nil,
		})
	}
	return text, &report, nil
}
