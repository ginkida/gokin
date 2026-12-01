package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestSDKMCPStatusSnapshotUsesRealOwnerAndDetachedMetadata(t *testing.T) {
	owner := ContextWithSDKConnection(t.Context(), func(ctx context.Context, request map[string]any) (json.RawMessage, error) {
		message := sdkTestRequest(request)
		result := any(map[string]any{})
		switch message.Method {
		case MethodInitialize:
			result = map[string]any{"protocolVersion": ProtocolVersion, "serverInfo": map[string]any{"name": "real server", "version": "2", "capabilities": map[string]any{"extensions": map[string]any{"private": "hidden"}}}}
		case MethodToolsList:
			result = map[string]any{"tools": []any{
				map[string]any{"name": "visible", "description": "real description", "annotations": map[string]any{"readOnlyHint": true, "destructiveHint": false, "openWorldHint": false}},
				map[string]any{"name": "hidden"},
			}}
		}
		return sdkTestResponse(message, result), nil
	})
	otherOwner := ContextWithSDKConnection(t.Context(), func(context.Context, map[string]any) (json.RawMessage, error) { return nil, nil })
	owned := sdkTestConfig(t, owner, "host")
	owned.AllowedTools = []string{"visible"}
	foreign := sdkTestConfig(t, otherOwner, "private")
	if err := owned.SetSDKToolPolicies(json.RawMessage(`[{"name":"visible","permission_policy":"always_ask"}]`)); err != nil {
		t.Fatal(err)
	}
	if err := foreign.SetSDKToolPolicies(json.RawMessage(`[{"name":"private","permission_policy":"always_deny"}]`)); err != nil {
		t.Fatal(err)
	}
	manager := NewManager([]*ServerConfig{owned, foreign,
		{Name: "sdk-looking-name", Transport: "sdk", URL: "https://token@example.invalid/?secret=hidden", Env: map[string]string{"SECRET": "hidden"}, Headers: map[string]string{"Authorization": "hidden"}},
		{Name: "plugin", pluginFingerprint: "private registration", Paused: true},
	})
	defer manager.Shutdown(t.Context())
	if rules := manager.SDKPermissionRules(owner); len(rules) != 1 || rules[0] != (SDKPermissionRule{Behavior: "ask", Tool: "mcp__host__visible"}) {
		t.Fatal("cold policy visibility", rules)
	}
	if rules := manager.SDKPermissionRules(otherOwner); len(rules) != 1 || rules[0].Tool != "mcp__private__private" {
		t.Fatal("foreign policy visibility", rules)
	}
	if err := manager.Connect(owner, "host"); err != nil {
		t.Fatal(err)
	}
	statuses := manager.SDKServerStatuses(owner)
	if len(statuses) != 3 || statuses[0].Name != "host" || statuses[1].Name != "plugin" || statuses[2].Name != "sdk-looking-name" {
		t.Fatal(statuses)
	}
	host := statuses[0]
	if host.Status != "connected" || host.Source != "sdk" || host.ServerInfo.Name != "real server" || host.ServerInfo.Version != "2" {
		t.Fatal(host)
	}
	if len(host.Tools) != 1 || host.Tools[0].Name != "visible" || host.Tools[0].Description != "real description" {
		t.Fatal(host.Tools)
	}
	hints := host.Tools[0].Annotations
	if hints == nil || hints.ReadOnly == nil || !*hints.ReadOnly || hints.Destructive == nil || *hints.Destructive || hints.OpenWorld == nil || *hints.OpenWorld {
		t.Fatal(hints)
	}
	if statuses[1].Status != "disabled" || statuses[1].Source != "plugin" || statuses[2].Source != "" {
		t.Fatal(statuses)
	}
	encoded, _ := json.Marshal(statuses)
	if strings.Contains(string(encoded), "hidden") || strings.Contains(string(encoded), "example.invalid") || strings.Contains(string(encoded), "Authorization") {
		t.Fatal("configuration leaked", string(encoded))
	}
	*host.Tools[0].Annotations.ReadOnly = false
	host.ServerInfo.Name = "mutated by caller"
	statuses[0].Name = "mutated"
	again := manager.SDKServerStatuses(owner)[0]
	if again.Name != "host" || again.ServerInfo.Name != "real server" || !*again.Tools[0].Annotations.ReadOnly {
		t.Fatal("snapshot aliases backend data", again)
	}
	if own := manager.SDKServerStatuses(otherOwner); len(own) != 3 || own[1].Name != "private" || own[1].Source != "sdk" {
		t.Fatal("owner visibility", own)
	}
}

func TestSDKMCPStatusPendingDoesNotWaitForHandshake(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	owner := ContextWithSDKConnection(t.Context(), func(ctx context.Context, request map[string]any) (json.RawMessage, error) {
		message := sdkTestRequest(request)
		if message.Method == MethodInitialize {
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return sdkTestResponse(message, map[string]any{"protocolVersion": ProtocolVersion, "serverInfo": map[string]any{"name": "host"}}), nil
		}
		return sdkTestResponse(message, map[string]any{"tools": []any{}}), nil
	})
	manager := NewManager([]*ServerConfig{sdkTestConfig(t, owner, "host")})
	defer manager.Shutdown(t.Context())
	done := make(chan error, 1)
	go func() { done <- manager.Connect(owner, "host") }()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("handshake did not start")
	}
	status := manager.SDKServerStatuses(owner)
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if len(status) != 1 || status[0].Status != "pending" || status[0].ServerInfo != nil || status[0].Tools != nil {
		t.Fatal(status)
	}
	if status := manager.SDKServerStatuses(owner); len(status) != 1 || status[0].Status != "connected" {
		t.Fatal(status)
	}
}

func TestSDKMCPStatusAuthenticationAndReplacement(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"REMOTE_SECRET_MUST_NOT_ESCAPE"}`))
	}))
	defer server.Close()
	cfg := &ServerConfig{Name: "auth", Transport: "http", URL: server.URL, Timeout: time.Second}
	manager := NewManager([]*ServerConfig{cfg})
	defer manager.Shutdown(t.Context())
	if err := manager.Connect(t.Context(), cfg.Name); err == nil {
		t.Fatal("401 unexpectedly connected")
	}
	status := manager.SDKServerStatuses(t.Context())
	if len(status) != 1 || status[0].Status != "needs-auth" || status[0].Error != "MCP authentication required" {
		t.Fatal(status)
	}
	if err := manager.UpdateServer(&ServerConfig{Name: cfg.Name, Transport: "stdio", Command: "never-run", AutoConnect: true}); err != nil {
		t.Fatal(err)
	}
	status = manager.SDKServerStatuses(t.Context())
	if status[0].Status != "failed" || status[0].Error != "MCP server is not connected" {
		t.Fatal("old generation auth state survived replacement", status)
	}
}

func TestSDKMCPToolHintsAreOptionalAndDoNotRejectTools(t *testing.T) {
	for _, raw := range []string{`null`, `"ignored"`, `[]`, `{"readOnlyHint":"wrong","destructiveHint":false,"openWorldHint":null,"unknown":"secret"}`} {
		var tool ToolInfo
		if err := json.Unmarshal([]byte(`{"name":"tool","annotations":`+raw+`}`), &tool); err != nil {
			t.Fatal(raw, err)
		}
		if tool.Annotations != nil && tool.Annotations.ReadOnlyHint != nil {
			t.Fatal("invalid hint accepted", raw)
		}
	}
}
