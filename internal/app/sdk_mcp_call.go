package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"time"

	"gokin/internal/mcp"
	"gokin/internal/permission"
	"gokin/internal/tools"
)

func sdkMCPCallCapabilities() []string {
	return []string{"mcp_call_result_not_for_model_v1", "mcp_call_check_permissions_v1"}
}

func (a *App) callSDKMCPTool(ctx context.Context, data json.RawMessage) (map[string]any, error) {
	var request struct {
		Subtype          string          `json:"subtype"`
		Tool             string          `json:"tool"`
		Arguments        map[string]any  `json:"arguments"`
		CheckPermissions json.RawMessage `json:"check_permissions"`
		RawResult        json.RawMessage `json:"result_not_for_model"`
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	decoder.UseNumber()
	if err := decoder.Decode(&request); err != nil {
		return nil, fmt.Errorf("invalid or unsupported local mcp_call request: %w", err)
	}
	for _, flag := range []json.RawMessage{request.CheckPermissions, request.RawResult} {
		if len(flag) != 0 && string(flag) != "true" && string(flag) != "false" {
			return nil, fmt.Errorf("mcp_call flags must be booleans")
		}
	}
	checked, raw := string(request.CheckPermissions) == "true", string(request.RawResult) == "true"

	a.mu.Lock()
	manager, policy, hookManager, workDir, session := a.mcpManager, a.permManager, a.hooksManager, a.workDir, a.session
	unavailable := a.shuttingDown || a.config != nil && a.config.Bare
	a.mu.Unlock()
	if manager == nil || unavailable || !mcp.IsLocalSDKMCPControl(ctx) {
		return nil, fmt.Errorf("local SDK MCP calls are unavailable")
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	ctx, _ = tools.ContextWithHeadlessPermissions(ctx, true, "")
	tool, err := manager.LocalSDKCallTool(ctx, request.Tool, raw)
	if err != nil {
		return nil, err
	}
	if names, restricted := a.toolCapabilitySnapshot(); restricted {
		ctx = tools.ContextWithToolCapabilityCeiling(ctx, names)
	}

	// Isolate this host call's registry, execution state and output from the
	// foreground turn. Its permission manager and hooks remain session-owned.
	registry := tools.NewRegistry()
	if err := registry.Register(tool); err != nil {
		return nil, err
	}
	executor := tools.NewExecutor(registry, nil, 2*time.Minute)
	if err := executor.BindWorkspace(tools.ExecutorWorkspace{Registry: registry, WorkDir: workDir}); err != nil {
		return nil, err
	}
	if session != nil {
		executor.SetSessionID(session.GetID())
	}
	if checked {
		if policy == nil {
			return nil, fmt.Errorf("The tool did not run: permission rules are unavailable")
		}
		executor.SetPermissions(policy)
		executor.SetHooks(hookManager)
		executor.SetPlanModeCheck(a.IsPlanningModeEnabled)
		if permission.PromptHandlerFromContext(ctx) == nil {
			ctx = permission.ContextWithPromptHandler(ctx, func(context.Context, *permission.Request) (permission.Decision, error) {
				return permission.DecisionDeny, fmt.Errorf("SDK host approval is unavailable")
			})
		}
	}
	result, err := executor.InvokeTool(ctx, tool.Name(), request.Arguments)
	if result.PolicyBlock != nil {
		return nil, fmt.Errorf("The tool did not run: %s", result.Error)
	}
	if err != nil {
		return nil, err
	}
	if result.HookStopReason != "" {
		return nil, fmt.Errorf("%s", result.HookStopReason)
	}
	if len(result.HostToolResponse) == 0 {
		return nil, fmt.Errorf("%s", result.Error)
	}
	return sdkMCPCallResponse(result)
}

func sdkMCPCallResponse(result tools.ToolResult) (map[string]any, error) {
	if len(result.HookUpdatedToolOutput) != 0 {
		return map[string]any{"content": result.HookUpdatedToolOutput}, nil
	}
	var payload map[string]any
	decoder := json.NewDecoder(bytes.NewReader(result.HostToolResponse))
	decoder.UseNumber()
	if err := decoder.Decode(&payload); err != nil {
		return nil, fmt.Errorf("invalid MCP tool response")
	}
	return payload, nil
}
