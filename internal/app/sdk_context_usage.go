package app

import (
	"context"
	"encoding/json"
	"fmt"
	"math"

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

func (a *App) sdkContextUsage(ctx context.Context, detailJSON json.RawMessage) (map[string]any, error) {
	detail := "full"
	if len(detailJSON) > 0 && (json.Unmarshal(detailJSON, &detail) != nil || detail != "summary" && detail != "full") {
		return nil, fmt.Errorf("context usage detail must be summary or full")
	}
	if err := a.lockSDKSessionLease(ctx); err != nil {
		return nil, err
	}
	a.mu.Lock()
	if a.shuttingDown || a.session == nil || a.config == nil {
		a.mu.Unlock()
		a.sessionLeaseMu.Unlock()
		return nil, fmt.Errorf("context usage requires an active session")
	}
	cl, cfg := a.client, a.config.Context
	last := a.sdkAPIUsage
	a.mu.Unlock()
	history, _, id := a.session.GetHistoryWithIdentity()
	lineage := conversationLineage{sessionID: id, epoch: a.recoveryEpoch.Load()}
	a.sessionLeaseMu.Unlock()

	snapshot, err := client.EstimateContextFootprint(cl, history)
	if err != nil {
		return nil, err
	}
	window := appcontext.GetModelLimits(snapshot.Model).MaxInputTokens
	if cfg.MaxInputTokens > 0 {
		window = cfg.MaxInputTokens
	}
	native, external := 0, 0
	mcpTools := []map[string]any{}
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
					mcpTools = append(mcpTools, map[string]any{
						"name": tool.ClaudeToolName(), "serverName": tool.GetServerName(),
						"tokens": declaration.Tokens, "isLoaded": true,
					})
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
		return nil, err
	}
	if !a.conversationLineageMatches(lineage) {
		return nil, fmt.Errorf("session changed during context read")
	}
	var apiUsage any
	if last.lineage == lineage && last.tokens != nil {
		apiUsage = last.tokens
	}
	result := map[string]any{
		"categories": rows, "totalTokens": used, "maxTokens": window, "rawMaxTokens": window,
		"percentage": math.Round(float64(used) * 100 / float64(window)),
		"gridRows":   sdkContextGrid(rows, window), "model": snapshot.Model,
		"memoryFiles": []any{}, "mcpTools": mcpTools, "agents": []any{},
		"isAutoCompactEnabled": cfg.EnableAutoSummary, "apiUsage": apiUsage,
		"gokin": map[string]any{"detail": detail, "estimated": true},
	}
	if cfg.EnableAutoSummary {
		result["autoCompactThreshold"] = compactAt
	}
	return result, nil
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
