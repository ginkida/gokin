package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	"gokin/internal/tools"
)

var sdkMCPNameSeparators = regexp.MustCompile(`[^a-zA-Z0-9_-]`)

// SDKCallTool is resolved from a connection's published MCP catalog and only
// registered with the executor dedicated to that host call.
type SDKCallTool struct {
	*MCPTool
	manager *Manager
	config  *ServerConfig
	raw     bool
}

func (m *Manager) LocalSDKCallTool(ctx context.Context, name string, raw bool) (*SDKCallTool, error) {
	if !IsLocalSDKMCPControl(ctx) {
		return nil, fmt.Errorf("MCP calls require a local SDK connection")
	}
	if !strings.HasPrefix(name, "mcp__") || len(name) > 1024 || strings.ContainsAny(name, "\x00\r\n") {
		return nil, fmt.Errorf("MCP call requires a fully qualified tool name")
	}
	cfg, tool, err := m.localSDKCallTarget(ctx, name)
	if err != nil {
		return nil, err
	}
	if tool == nil {
		connectCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		err := m.connect(connectCtx, cfg.Name, cfg)
		cancel()
		if err != nil {
			return nil, fmt.Errorf("connect MCP server %q: %w", cfg.Name, err)
		}
		m.notifyToolsChanged(cfg.Name)
		current, discovered, err := m.localSDKCallTarget(ctx, name)
		if err != nil {
			return nil, err
		}
		if current != cfg || discovered == nil {
			return nil, fmt.Errorf("MCP server %q changed during tool discovery", cfg.Name)
		}
		tool = discovered
	}
	return &SDKCallTool{MCPTool: tool, manager: m, config: cfg, raw: raw}, nil
}

// A disconnected server is selected by its configured namespace. Connected
// servers must have published the exact tool. A namespace collision is refused
// before any connection is opened, regardless of discovery order.
func (m *Manager) localSDKCallTarget(ctx context.Context, name string) (*ServerConfig, *MCPTool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.closed {
		return nil, nil, fmt.Errorf("MCP manager is shut down")
	}
	var selected *ServerConfig
	var published *MCPTool
	for _, entry := range m.tools {
		tool, ok := entry.(*MCPTool)
		if !ok || tool.client == nil || !tool.matchesSDKCallName(name) {
			continue
		}
		cfg := m.servers[tool.serverName]
		if !sdkCanControlServer(ctx, cfg) ||
			m.clients[tool.serverName] != tool.client || tool.client.config != cfg {
			continue
		}
		if selected != nil {
			return nil, nil, fmt.Errorf("MCP tool name %q is ambiguous", name)
		}
		selected, published = cfg, tool
	}
	for server, cfg := range m.servers {
		if m.clients[server] != nil || !sdkCanControlServer(ctx, cfg) || !cfg.matchesColdSDKTool(name) {
			continue
		}
		if selected != nil {
			return nil, nil, fmt.Errorf("MCP tool name %q is ambiguous", name)
		}
		selected = cfg
	}
	if selected == nil {
		return nil, nil, fmt.Errorf("MCP tool %q is unavailable", name)
	}
	if selected.Transport == "sdk" {
		return nil, nil, fmt.Errorf("MCP tool %q is provided by the SDK host; call it directly", name)
	}
	if selected.Paused {
		return nil, nil, fmt.Errorf("MCP server %q is disabled", selected.Name)
	}
	return selected, published, nil
}

func (cfg *ServerConfig) matchesColdSDKTool(name string) bool {
	canonicalPrefix := cfg.pluginToolPrefix
	if canonicalPrefix == "" {
		canonicalPrefix = "mcp__" + cfg.Name + "__"
	}
	normalizedPrefix := "mcp__" + sdkMCPNameSeparators.ReplaceAllString(cfg.Name, "_") + "__"
	for _, prefix := range []string{canonicalPrefix, normalizedPrefix} {
		if tool, ok := strings.CutPrefix(name, prefix); ok && tool != "" && cfg.ToolAllowed(tool) {
			return true
		}
	}
	return false
}

func (t *MCPTool) matchesSDKCallName(name string) bool {
	if name == t.ClaudeToolName() {
		return true
	}
	server := sdkMCPNameSeparators.ReplaceAllString(t.serverName, "_")
	return name == "mcp__"+server+"__"+t.toolName
}

func (t *SDKCallTool) current(ctx context.Context) error {
	if err := t.config.CheckReady(ctx); err != nil {
		return err
	}
	m := t.manager
	m.mu.RLock()
	defer m.mu.RUnlock()
	if !m.closed && m.servers[t.serverName] == t.config && !t.config.Paused &&
		m.clients[t.serverName] == t.client && sdkCanControlServer(ctx, t.config) {
		for _, entry := range m.tools {
			if entry == t.MCPTool {
				return nil
			}
		}
	}
	return fmt.Errorf("MCP tool changed during the SDK call")
}

func (t *SDKCallTool) Execute(ctx context.Context, args map[string]any) (tools.ToolResult, error) {
	if err := t.current(ctx); err != nil {
		return tools.ToolResult{}, err
	}
	if err := t.config.checkSDKToolPolicy(ctx, t.toolName, args); err != nil {
		return tools.ToolResult{}, err
	}
	generation := t.client.generation.Load()
	var raw json.RawMessage
	if err := t.client.callTyped(ctx, MethodToolsCall, &CallToolParams{Name: t.toolName, Arguments: args}, &raw); err != nil {
		return tools.ToolResult{}, err
	}
	if len(raw) > 10<<20 {
		return tools.ToolResult{}, fmt.Errorf("MCP tool result exceeds 10 MiB")
	}
	var response struct {
		Content           json.RawMessage `json:"content"`
		StructuredContent json.RawMessage `json:"structuredContent,omitempty"`
		Meta              json.RawMessage `json:"_meta,omitempty"`
		IsError           bool            `json:"isError,omitempty"`
		Legacy            *string         `json:"toolResult,omitempty"`
	}
	if err := json.Unmarshal(raw, &response); err != nil || (len(response.Content) == 0 && response.Legacy == nil) {
		return tools.ToolResult{}, fmt.Errorf("invalid MCP tool result")
	}
	if t.client.generation.Load() != generation {
		return tools.ToolResult{}, fmt.Errorf("MCP connection changed during the SDK call")
	}
	if err := t.current(ctx); err != nil {
		return tools.ToolResult{}, err
	}
	if response.Legacy != nil && len(response.Content) == 0 {
		response.Content, _ = json.Marshal(*response.Legacy)
	}
	response.Legacy = nil
	if !t.raw && len(response.StructuredContent) != 0 && string(response.StructuredContent) != "null" {
		response.Content, _ = json.Marshal(string(response.StructuredContent))
	}
	payload, err := json.Marshal(response)
	if err != nil {
		return tools.ToolResult{}, err
	}
	result := tools.NewSuccessResult(string(payload))
	if response.IsError {
		result = tools.NewErrorResult(string(payload))
	}
	result.HostToolResponse = payload
	result.HookToolResponse = response.Content
	return result, nil
}
