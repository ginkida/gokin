package app

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"

	"gokin/internal/client"
	appcontext "gokin/internal/context"
	"gokin/internal/mcp"
)

type sdkContextAPIUsage struct {
	lineage conversationLineage
	tokens  map[string]any
}

func (a *App) observeSDKContextUsage(lineage conversationLineage, event client.MessageEvent) {
	if event.Kind != "end" || event.Response == nil || event.AgentID != "" || event.ParentToolUseID != "" ||
		event.Response.TotalInputTokens() == 0 && event.Response.OutputTokens <= 0 {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	// An auxiliary worker finishing after a clear cannot overwrite the usage
	// of the replacement conversation.
	if a.recoveryEpoch.Load() == lineage.epoch && a.session.GetID() == lineage.sessionID {
		a.sdkAPIUsage = sdkContextAPIUsage{lineage: lineage, tokens: sdkUsage(event.Response)}
	}
}

type sdkContextCategory struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Tokens int    `json:"tokens"`
	Color  string `json:"color"`
	Kind   string `json:"kind"`
}

type sdkContextCell struct {
	Name       string  `json:"categoryName"`
	Color      string  `json:"color"`
	Tokens     int     `json:"tokens"`
	Filled     bool    `json:"isFilled"`
	Percentage float64 `json:"percentage"`
	Fullness   float64 `json:"squareFullness"`
}

type sdkContextMCPTool struct {
	Name       string `json:"name"`
	ServerName string `json:"server_name"`
	Tokens     int    `json:"tokens"`
}

type sdkContextReport struct {
	model                     string
	used, window, modelWindow int
	compactAt                 int
	autoSummary               bool
	categories                []sdkContextCategory
	mcpTools                  []sdkContextMCPTool
	apiUsage                  any
}

func (a *App) sdkContextUsage(ctx context.Context, detailJSON json.RawMessage) (map[string]any, error) {
	detail := "full"
	if len(detailJSON) > 0 && (json.Unmarshal(detailJSON, &detail) != nil || detail != "summary" && detail != "full") {
		return nil, fmt.Errorf("context usage detail must be summary or full")
	}
	report, err := a.captureSDKContextUsage(ctx)
	if err != nil {
		return nil, err
	}
	mcpTools := make([]map[string]any, 0, len(report.mcpTools))
	for _, tool := range report.mcpTools {
		mcpTools = append(mcpTools, map[string]any{
			"name": tool.Name, "serverName": tool.ServerName, "tokens": tool.Tokens, "isLoaded": true,
		})
	}
	result := map[string]any{
		"categories": report.categories, "totalTokens": report.used, "maxTokens": report.window, "rawMaxTokens": report.window,
		"percentage": report.percentage(), "gridRows": sdkContextGrid(report.categories, report.window), "model": report.model,
		"memoryFiles": []any{}, "mcpTools": mcpTools, "agents": []any{},
		"isAutoCompactEnabled": report.autoSummary, "apiUsage": report.apiUsage,
		"gokin": map[string]any{"detail": detail, "estimated": true},
	}
	if report.autoSummary {
		result["autoCompactThreshold"] = report.compactAt
	}
	return result, nil
}

func (a *App) captureSDKContextUsage(ctx context.Context) (sdkContextReport, error) {
	if err := a.lockSDKSessionLease(ctx); err != nil {
		return sdkContextReport{}, err
	}
	a.mu.Lock()
	if a.shuttingDown || a.session == nil || a.config == nil {
		a.mu.Unlock()
		a.sessionLeaseMu.Unlock()
		return sdkContextReport{}, fmt.Errorf("context usage requires an active session")
	}
	cl, cfg := a.client, a.config.Context
	last := a.sdkAPIUsage
	a.mu.Unlock()
	history, _, id := a.session.GetHistoryWithIdentity()
	lineage := conversationLineage{sessionID: id, epoch: a.recoveryEpoch.Load()}
	a.sessionLeaseMu.Unlock()

	snapshot, err := client.EstimateContextFootprint(cl, history)
	if err != nil {
		return sdkContextReport{}, err
	}
	modelWindow := appcontext.GetProviderModelLimits(snapshot.Provider, snapshot.Model).MaxInputTokens
	window := modelWindow
	if limit := cfg.InputWindow(snapshot.Provider, snapshot.Model); limit > 0 {
		window = limit
	}
	native, external := 0, 0
	mcpTools := []sdkContextMCPTool{}
	visibleServers := map[string]bool{}
	for _, server := range a.sdkMCPStatus(ctx) {
		visibleServers[server.Name] = true
	}
	for _, declaration := range snapshot.Tools {
		if a.registry != nil {
			registered, ok := a.registry.Get(declaration.Name)
			if tool, isMCP := registered.(*mcp.MCPTool); ok && isMCP {
				external += declaration.Tokens
				if visibleServers[tool.GetServerName()] {
					mcpTools = append(mcpTools, sdkContextMCPTool{tool.ClaudeToolName(), tool.GetServerName(), declaration.Tokens})
				}
				continue
			}
		}
		native += declaration.Tokens
	}

	used := snapshot.Instructions + native + external + snapshot.Messages
	rows := []sdkContextCategory{
		{"system_prompt", "System prompt", snapshot.Instructions, "blue", "used"},
		{"system_tools", "System tools", native, "cyan", "used"},
	}
	if external > 0 {
		rows = append(rows, sdkContextCategory{"mcp_tools", "MCP tools", external, "magenta", "used"})
	}
	rows = append(rows, sdkContextCategory{"messages", "Messages", snapshot.Messages, "green", "used"})
	free := max(0, window-used)
	var compactAt int
	if cfg.EnableAutoSummary {
		ratio := cfg.AutoCompactThreshold
		if ratio <= 0 {
			ratio = 0.75
		}
		compactAt = int(float64(window) * min(ratio, 1))
		buffer := min(free, window-compactAt)
		rows = append(rows, sdkContextCategory{"autocompact_buffer", "Autocompact buffer", buffer, "yellow", "buffer"})
		free -= buffer
	}
	rows = append(rows, sdkContextCategory{"free_space", "Free space", free, "gray", "free"})
	if err := ctx.Err(); err != nil {
		return sdkContextReport{}, err
	}
	if !a.conversationLineageMatches(lineage) {
		return sdkContextReport{}, fmt.Errorf("session changed during context read")
	}
	var apiUsage any
	if last.lineage == lineage && last.tokens != nil {
		apiUsage = last.tokens
	}
	return sdkContextReport{
		model: snapshot.Model, used: used, window: window, modelWindow: modelWindow, compactAt: compactAt,
		autoSummary: cfg.EnableAutoSummary, categories: rows, mcpTools: mcpTools, apiUsage: apiUsage,
	}, nil
}

func (report sdkContextReport) percentage() float64 {
	return math.Round(float64(report.used) * 100 / float64(report.window))
}

func (report sdkContextReport) slashPayload() map[string]any {
	categories := make([]map[string]any, 0, len(report.categories))
	for _, row := range report.categories {
		categories = append(categories, map[string]any{"name": row.Name, "tokens": row.Tokens, "kind": row.Kind})
	}
	payload := map[string]any{
		"model": report.model, "total_tokens": report.used, "raw_max_tokens": report.window, "percentage": report.percentage(),
		"categories": categories, "mcp_tools": report.mcpTools, "memory_files": []any{}, "agents": []any{},
	}
	if report.used > report.window {
		kind := "hard_limit"
		if report.window < report.modelWindow {
			kind = "compaction_window"
		}
		payload["over_limit"] = map[string]any{"tokens_over": report.used - report.window, "kind": kind}
	}
	return payload
}

func (report sdkContextReport) markdown() string {
	var text strings.Builder
	percent := fmt.Sprintf("%.1f%%", 100*float64(report.used)/float64(report.window))
	if report.used > 0 && percent == "0.0%" {
		percent = "<0.1%"
	}
	fmt.Fprintf(&text, "## Context usage\n\n%s uses an estimated %d of %d tokens (%s).\n\n", report.model,
		report.used, report.window, percent)
	if report.used > report.window {
		fmt.Fprintf(&text, "Over the context window by **%d tokens**. Use /compact to shorten the history.\n\n", report.used-report.window)
	} else if report.autoSummary {
		fmt.Fprintf(&text, "Automatic compaction threshold **%d tokens**.\n\n", report.compactAt)
	}
	text.WriteString("| Category | Tokens |\n| --- | ---: |\n")
	for _, row := range report.categories {
		fmt.Fprintf(&text, "| %s | %d |\n", row.Name, row.Tokens)
	}
	return strings.TrimSuffix(text.String(), "\n")
}

// ContextUsageReport implements the interactive /context command.
func (a *App) ContextUsageReport(ctx context.Context) (string, error) {
	report, err := a.captureSDKContextUsage(ctx)
	if err != nil {
		return "", err
	}
	return report.markdown(), nil
}

func (a *App) headlessContextReport(ctx context.Context, presenter headlessOutputPresenter) (string, map[string]any, error) {
	report, err := a.captureSDKContextUsage(ctx)
	if err != nil {
		return "", nil, err
	}
	text, details := report.markdown(), report.slashPayload()
	if sdk, ok := presenter.(*sdkJSONPresenter); ok {
		text = sdk.emitLocalReport(report.model, text, "context_usage", details)
	}
	return text, details, nil
}

func sdkContextGrid(categories []sdkContextCategory, window int) [][]sdkContextCell {
	grid := make([][]sdkContextCell, 0, 10)
	pos, category := 0, 0
	end := categories[0].Tokens
	occupied := window - categories[len(categories)-1].Tokens
	for y := 0; y < 10; y++ {
		row := make([]sdkContextCell, 0, 10)
		for x := 0; x < 10; x++ {
			for end <= pos && category+1 < len(categories) {
				category++
				end += categories[category].Tokens
			}
			index := y*10 + x + 1
			next := index*(window/100) + index*(window%100)/100
			entry := categories[category]
			cellsTokens := next - pos
			row = append(row, sdkContextCell{
				Name: entry.Name, Color: entry.Color, Filled: entry.Kind != "free",
				Tokens: cellsTokens, Percentage: float64(cellsTokens) * 100 / float64(window),
				Fullness: float64(max(0, min(occupied, next)-pos)) / float64(max(1, cellsTokens)),
			})
			pos = next
		}
		grid = append(grid, row)
	}
	return grid
}
