package mcp

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"
)

func TestSDKToolPolicyRequiresOneShotExactBackendGrant(t *testing.T) {
	var calls atomic.Int32
	ctx := ContextWithSDKConnection(t.Context(), func(ctx context.Context, request map[string]any) (json.RawMessage, error) {
		message := sdkTestRequest(request)
		result := any(map[string]any{})
		switch message.Method {
		case MethodInitialize:
			result = map[string]any{"protocolVersion": ProtocolVersion, "serverInfo": map[string]any{"name": "host", "version": "1"}}
		case MethodToolsCall:
			calls.Add(1)
			result = map[string]any{"content": []any{map[string]any{"type": "text", "text": "effect"}}}
		}
		if message.IsNotification() {
			message.ID = 0
		}
		return sdkTestResponse(message, result), nil
	})
	cfg := sdkTestConfig(t, ctx, "host")
	if err := cfg.SetSDKToolPolicies(json.RawMessage(`[{"name":"echo","permission_policy":"always_ask"}]`)); err != nil {
		t.Fatal(err)
	}
	client, err := NewClient(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if err := client.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	args := map[string]any{"value": "original"}
	if _, err := client.CallTool(ctx, "echo", args); err == nil {
		t.Fatal("direct client bypassed SDK ask")
	}
	tool := NewMCPTool(client, "host", "", &ToolInfo{Name: "echo"})
	requirement := tool.PermissionRequirement(args)
	approved := requirement.BindApproval(ctx)
	if _, err := client.CallTool(approved, "echo", map[string]any{"value": "changed"}); err == nil {
		t.Fatal("grant authorized changed input")
	}
	if _, err := client.CallTool(approved, "echo", args); err != nil {
		t.Fatal(err)
	}
	if _, err := client.CallTool(approved, "echo", args); err == nil {
		t.Fatal("grant authorized a second effect")
	}
	if calls.Load() != 1 {
		t.Fatal("unexpected effects", calls.Load())
	}
	stale := tool.PermissionRequirement(args)
	if err := cfg.SetSDKToolPolicies(json.RawMessage(`[{"name":"echo","permission_policy":"always_deny"}]`)); err != nil {
		t.Fatal(err)
	}
	if stale.Valid() {
		t.Fatal("pending SDK grant not revoked")
	}
	if _, err := client.CallTool(stale.BindApproval(ctx), "echo", args); err == nil {
		t.Fatal("deny bypassed after policy change")
	}
	if calls.Load() != 1 {
		t.Fatal("revoked call reached peer")
	}
}

func TestSDKToolInitializeAddsRestrictionsAndIgnoresGrants(t *testing.T) {
	ctx := ContextWithSDKConnection(t.Context(), func(context.Context, map[string]any) (json.RawMessage, error) { return nil, nil })
	m := NewManager(nil)
	defer m.Shutdown(t.Context())
	cfg := sdkTestConfig(t, ctx, "host")
	if err := cfg.SetSDKToolPolicies(json.RawMessage(`[{"name":"echo","permission_policy":"always_ask"},{"name":"ignored","permission_policy":"always_allow"}]`)); err != nil {
		t.Fatal(err)
	}
	if _, err := m.AddSDKServers(ctx, []*ServerConfig{cfg}); err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{`[]`, `[{"name":"echo","permission_policy":"always_allow"}]`, `[{"name":"echo","permission_policy":"always_deny"}]`, `[{"name":"echo","permission_policy":"always_ask"}]`} {
		candidate := sdkTestConfig(t, ctx, "host")
		if err := candidate.SetSDKToolPolicies(json.RawMessage(raw)); err != nil {
			t.Fatal(err)
		}
		if _, err := m.AddSDKServers(ctx, []*ServerConfig{candidate}); err != nil {
			t.Fatal(err)
		}
		policy, _ := cfg.sdk.policySnapshot("echo")
		if policy == "" {
			t.Fatal("initialize removed restriction", raw)
		}
	}
	if policy, _ := cfg.sdk.policySnapshot("echo"); policy != "deny" {
		t.Fatal("deny weakened", policy)
	}
	if policy, _ := cfg.sdk.policySnapshot("ignored"); policy != "" {
		t.Fatal("always_allow became a grant", policy)
	}
	if err := cfg.SetSDKToolPolicies(json.RawMessage(`[false,{"permission_policy":"always_deny"},{"name":"unknown","permission_policy":"unsupported"}]`)); err != nil {
		t.Fatal(err)
	}
	if policy, _ := cfg.sdk.policySnapshot("unknown"); policy != "ask" {
		t.Fatal("unknown policy did not require UI", policy)
	}
}
