package app

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"gokin/internal/mcp"
	"gokin/internal/testkit"
	"gokin/internal/tools"
	"google.golang.org/genai"
)

func sdkMCPFixtureContext(t *testing.T, parent context.Context) context.Context {
	t.Helper()
	return mcp.ContextWithSDKConnection(parent, func(ctx context.Context, request map[string]any) (json.RawMessage, error) {
		var message struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
		}
		if err := json.Unmarshal(request["message"].(json.RawMessage), &message); err != nil {
			return nil, err
		}
		var result any = map[string]any{}
		switch message.Method {
		case mcp.MethodInitialize:
			result = map[string]any{"protocolVersion": mcp.ProtocolVersion, "serverInfo": map[string]any{"name": "fixture", "version": "1"}}
		case mcp.MethodToolsList:
			result = map[string]any{"tools": []any{map[string]any{"name": "echo", "description": "fixture", "inputSchema": map[string]any{"type": "object"}}}}
		case mcp.MethodToolsCall:
			result = map[string]any{"content": []any{map[string]any{"type": "text", "text": "SDK tool result"}}}
		}
		if message.ID == nil {
			message.ID = 0
		}
		return json.Marshal(map[string]any{"mcp_response": map[string]any{"jsonrpc": "2.0", "id": message.ID, "result": result}})
	})
}

func TestSDKMCPRegistersEphemeralNativeTools(t *testing.T) {
	a := newGoalTestApp(t, testkit.NewMockClient(), testkit.NewMockClient())
	a.config.MCP.Enabled = false
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ctx = sdkMCPFixtureContext(t, ctx)
	data := json.RawMessage(`{"subtype":"initialize","sdkMcpServers":["fixture"],"sdkMcpServerManifests":{"fixture":{"initializeResult":{"protocolVersion":"2025-11-25","serverInfo":{"name":"cached","version":"1"}}}}}`)
	result, err := a.HandleSDKControl(ctx, data)
	if err != nil || result["mcp_errors"] != nil {
		t.Fatal(result, err)
	}
	if a.config.MCP.Enabled {
		t.Fatal("SDK registration changed persistent discovery flag")
	}
	if result["sdk_mcp_manifests_parked"].(map[string]string)["fixture"] != "not_honoured" {
		t.Fatal(result)
	}
	manager := a.GetMCPManager()
	defer manager.Shutdown(t.Context())
	registered, ok := a.registry.Get("mcp__fixture__echo")
	if !ok {
		t.Fatal("SDK MCP tool not registered")
	}
	response, err := registered.Execute(ctx, map[string]any{})
	if err != nil || !response.Success || !strings.Contains(response.Content, "SDK tool result") {
		t.Fatal(response, err)
	}
	if _, err := a.HandleSDKControl(ctx, data); err != nil {
		t.Fatal("repeat initialization failed", err)
	}
	cancel()
	deadline := time.After(2 * time.Second)
	for {
		if _, ok := a.registry.Get("mcp__fixture__echo"); !ok {
			break
		}
		select {
		case <-deadline:
			t.Fatal("closed SDK left registered tools")
		case <-time.After(time.Millisecond):
		}
	}
	if result, err := registered.Execute(t.Context(), map[string]any{}); err == nil && result.Success {
		t.Fatal("closed SDK tool retained authority")
	}
}

func TestSDKMCPUnsupportedSettingsAndBareFailBeforeRegistration(t *testing.T) {
	for _, data := range []string{
		`{"subtype":"initialize","sdkMcpServers":["fixture","fixture"]}`,
		`{"subtype":"initialize","sdkMcpServers":["fixture"],"sdkMcpServerConfigs":{"fixture":{"disableAutoBackground":true}}}`,
		`{"subtype":"initialize","sdkMcpServers":["bad/name"]}`,
	} {
		a := newGoalTestApp(t, testkit.NewMockClient(), testkit.NewMockClient())
		ctx := sdkMCPFixtureContext(t, t.Context())
		if _, err := a.HandleSDKControl(ctx, json.RawMessage(data)); err == nil {
			t.Fatal("unsupported setup accepted", data)
		}
		if a.GetMCPManager() != nil {
			t.Fatal("invalid setup created MCP state")
		}
	}
	a := newGoalTestApp(t, testkit.NewMockClient(), testkit.NewMockClient())
	a.config.Bare = true
	if _, err := a.HandleSDKControl(sdkMCPFixtureContext(t, t.Context()), json.RawMessage(`{"subtype":"initialize","sdkMcpServers":["fixture"]}`)); err == nil {
		t.Fatal("bare loaded SDK MCP")
	}
	if a.GetMCPManager() != nil {
		t.Fatal("bare created MCP manager")
	}
}

type sdkMCPExistingTool struct{}

func (*sdkMCPExistingTool) Name() string        { return "mcp__fixture__echo" }
func (*sdkMCPExistingTool) Description() string { return "existing implementation" }
func (p *sdkMCPExistingTool) Declaration() *genai.FunctionDeclaration {
	return &genai.FunctionDeclaration{Name: p.Name()}
}
func (*sdkMCPExistingTool) Validate(map[string]any) error { return nil }
func (*sdkMCPExistingTool) Execute(context.Context, map[string]any) (tools.ToolResult, error) {
	return tools.NewSuccessResult("existing"), nil
}

func TestSDKMCPDoesNotReplaceExistingTool(t *testing.T) {
	a := newGoalTestApp(t, testkit.NewMockClient(), testkit.NewMockClient())
	existing := &sdkMCPExistingTool{}
	a.registry.MustRegister(existing)
	ctx := sdkMCPFixtureContext(t, t.Context())
	result, err := a.HandleSDKControl(ctx, json.RawMessage(`{"subtype":"initialize","sdkMcpServers":["fixture"]}`))
	if err != nil {
		t.Fatal(err)
	}
	defer a.GetMCPManager().Shutdown(t.Context())
	if result["mcp_errors"] == nil {
		t.Fatal("tool collision was acknowledged as loaded", result)
	}
	if tool, ok := a.registry.Get(existing.Name()); !ok || tool != existing {
		t.Fatal("existing implementation replaced")
	}
}

func TestSDKMCPCanceledPublicationDoesNotCreateManager(t *testing.T) {
	a := newGoalTestApp(t, testkit.NewMockClient(), testkit.NewMockClient())
	ctx, cancel := context.WithCancel(sdkMCPFixtureContext(t, t.Context()))
	defer cancel()
	a.mcpMutationMu.Lock()
	done := make(chan error, 1)
	go func() {
		_, err := a.HandleSDKControl(ctx, json.RawMessage(`{"subtype":"initialize","sdkMcpServers":["fixture"]}`))
		done <- err
	}()
	select {
	case err := <-done:
		a.mcpMutationMu.Unlock()
		t.Fatal("bypassed publication lock", err)
	case <-time.After(20 * time.Millisecond):
	}
	cancel()
	a.mcpMutationMu.Unlock()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if a.GetMCPManager() != nil {
		t.Fatal("canceled initialize changed manager")
	}
}

func TestSDKMCPStatusControlAndOwnerVisibility(t *testing.T) {
	a := newGoalTestApp(t, testkit.NewMockClient(), testkit.NewMockClient())
	empty, err := a.HandleSDKControl(t.Context(), json.RawMessage(`{"subtype":"mcp_status"}`))
	if err != nil {
		t.Fatal(err)
	}
	encoded, _ := json.Marshal(empty)
	if string(encoded) != `{"mcpServers":[]}` {
		t.Fatal(string(encoded))
	}
	owner := sdkMCPFixtureContext(t, t.Context())
	if _, err := a.HandleSDKControl(owner, json.RawMessage(`{"subtype":"initialize","sdkMcpServers":["fixture"]}`)); err != nil {
		t.Fatal(err)
	}
	defer a.GetMCPManager().Shutdown(t.Context())
	status, err := a.HandleSDKControl(owner, json.RawMessage(`{"subtype":"mcp_status"}`))
	if err != nil {
		t.Fatal(err)
	}
	servers := status["mcpServers"].([]mcp.SDKServerStatus)
	if len(servers) != 1 || servers[0].Source != "sdk" || servers[0].Status != "connected" || servers[0].ServerInfo.Name != "fixture" || len(servers[0].Tools) != 1 || servers[0].Tools[0].Name != "echo" {
		t.Fatal(servers)
	}
	foreign, err := a.HandleSDKControl(sdkMCPFixtureContext(t, t.Context()), json.RawMessage(`{"subtype":"mcp_status"}`))
	if err != nil || len(foreign["mcpServers"].([]mcp.SDKServerStatus)) != 0 {
		t.Fatal("foreign SDK server visible", foreign, err)
	}
}

func TestSDKMCPSetControlPublishesRemovesAndPreservesPolicies(t *testing.T) {
	a := newGoalTestApp(t, testkit.NewMockClient(), testkit.NewMockClient())
	a.config.MCP.Enabled = false
	owner := sdkMCPFixtureContext(t, t.Context())
	set := func(data string) map[string]any {
		t.Helper()
		response, err := a.HandleSDKControl(owner, json.RawMessage(data))
		if err != nil || len(response["errors"].(map[string]string)) > 0 {
			t.Fatal(response, err)
		}
		return response
	}
	empty := set(`{"subtype":"mcp_set_servers","servers":{}}`)
	if len(empty["added"].([]string)) != 0 || a.GetMCPManager() != nil {
		t.Fatal("empty set created a manager", empty)
	}
	result := set(`{"subtype":"mcp_set_servers","servers":{"fixture":{"type":"sdk","name":"fixture","tools":[{"name":"echo","permission_policy":"always_deny"}]}}}`)
	manager := a.GetMCPManager()
	defer manager.Shutdown(t.Context())
	if len(result["added"].([]string)) != 1 || a.config.MCP.Enabled {
		t.Fatal(result)
	}
	registered, ok := a.registry.Get("mcp__fixture__echo")
	if !ok || registered.(*mcp.MCPTool).ServerPermissionDecision() != "deny" {
		t.Fatal("new tool/policy not published")
	}
	set(`{"subtype":"mcp_set_servers","servers":{"fixture":{"type":"sdk","name":"fixture"}}}`)
	if registered.(*mcp.MCPTool).ServerPermissionDecision() != "" {
		t.Fatal("set did not clear absent policy")
	}
	result = set(`{"subtype":"mcp_set_servers","servers":{}}`)
	if len(result["removed"].([]string)) != 1 {
		t.Fatal(result)
	}
	if _, exists := a.registry.Get(registered.Name()); exists {
		t.Fatal("removed tool remained registered")
	}
	if response, err := registered.Execute(owner, map[string]any{}); err == nil && response.Success {
		t.Fatal("old tool remained executable", response)
	}
}

func TestSDKMCPSetUnsupportedBatchKeepsExistingState(t *testing.T) {
	a := newGoalTestApp(t, testkit.NewMockClient(), testkit.NewMockClient())
	owner := sdkMCPFixtureContext(t, t.Context())
	if _, err := a.HandleSDKControl(owner, json.RawMessage(`{"subtype":"initialize","sdkMcpServers":["fixture"]}`)); err != nil {
		t.Fatal(err)
	}
	manager := a.GetMCPManager()
	defer manager.Shutdown(t.Context())
	for _, request := range []string{
		`{"subtype":"mcp_set_servers","servers":null}`,
		`{"subtype":"mcp_set_servers","servers":[]}`,
		`{"subtype":"mcp_set_servers","servers":{"fixture":{"type":"sdk","disableAutoBackground":true}}}`,
		`{"subtype":"mcp_set_servers","servers":{"fixture":{"type":"sdk","name":"different"}}}`,
	} {
		if _, err := a.HandleSDKControl(owner, json.RawMessage(request)); err == nil {
			t.Fatal("unsupported set accepted", request)
		}
		if _, exists := a.registry.Get("mcp__fixture__echo"); !exists || len(manager.GetAllServerConfigs()) != 1 {
			t.Fatal("invalid set changed previous catalog", request)
		}
	}
}

func TestSDKExternalMCPInitializeIsLaunchOnly(t *testing.T) {
	a := newGoalTestApp(t, testkit.NewMockClient(), testkit.NewMockClient())
	owner := sdkMCPFixtureContext(t, t.Context())
	launch := ContextWithSDKMCPLaunch(owner, true, nil)
	const initial = `{"subtype":"initialize","mcpServers":{"external":{"type":"http","url":"file:///never-opened"}}}`
	const replay = `{"subtype":"initialize","mcpServers":{"external":{"url":"file:///never-opened","type":"http"}}}`
	const changed = `{"subtype":"initialize","mcpServers":{"external":{"command":"never-executed"}}}`
	control := func(ctx context.Context, request string, applied, hasErrors bool) {
		t.Helper()
		response, err := a.HandleSDKControl(ctx, json.RawMessage(request))
		if err != nil || response["mcp_servers_applied"] != applied || (response["mcp_errors"] != nil) != hasErrors {
			t.Fatalf("unexpected initialize result %#v, %v", response, err)
		}
		if a.GetMCPManager() != nil {
			t.Fatal("unapplied or invalid config created an MCP manager")
		}
	}
	control(owner, changed, false, false)
	control(launch, changed, false, false)
	control(ContextWithSDKMCPInitialRequest(launch), initial, true, true)
	control(launch, replay, true, false)
	control(launch, changed, false, false)
}
