package mcp

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"
)

func sdkSetOwner(t *testing.T) context.Context {
	t.Helper()
	return ContextWithSDKConnection(t.Context(), func(context.Context, map[string]any) (json.RawMessage, error) { return nil, nil })
}

func TestSDKMCPSetPreservesUnrelatedOwnersAndRetiresRemovedTools(t *testing.T) {
	owner, foreignOwner := sdkSetOwner(t), sdkSetOwner(t)
	old := sdkTestConfig(t, owner, "old")
	foreign := sdkTestConfig(t, foreignOwner, "foreign")
	native := &ServerConfig{Name: "native", Transport: "stdio", Command: "never-run"}
	plugin := &ServerConfig{Name: "plugin", pluginFingerprint: "private source"}
	manager := NewManager([]*ServerConfig{old, foreign, native, plugin})
	defer manager.Shutdown(t.Context())
	result, err := manager.ReplaceSDKServers(owner, []*ServerConfig{sdkTestConfig(t, owner, "new")})
	if err != nil || len(result.Added) != 1 || result.Added[0] != "new" || len(result.Removed) != 1 || result.Removed[0] != "old" {
		t.Fatal(result, err)
	}
	if old.CheckReady(owner) == nil {
		t.Fatal("removed config retained authority")
	}
	if manager.RemoveSDKServer(old) {
		t.Fatal("stale lifetime callback removed a different generation")
	}
	for _, cfg := range []*ServerConfig{native, plugin, foreign} {
		if live, ok := manager.GetServerConfig(cfg.Name); !ok || live != cfg {
			t.Fatal("unrelated registration changed", cfg.Name)
		}
	}
	result, err = manager.ReplaceSDKServers(owner, nil)
	if err != nil || len(result.Added) != 0 || len(result.Removed) != 1 || result.Removed[0] != "new" {
		t.Fatal(result, err)
	}
	if len(manager.GetAllServerConfigs()) != 3 {
		t.Fatal("empty set removed unrelated catalogs")
	}
}

func TestSDKMCPSetReplacesPoliciesWithoutReplacingTransportSettings(t *testing.T) {
	owner := sdkSetOwner(t)
	old := sdkTestConfig(t, owner, "host")
	if err := old.SetSDKToolPolicies(json.RawMessage(`[{"name":"echo","permission_policy":"always_ask"}]`)); err != nil {
		t.Fatal(err)
	}
	manager := NewManager([]*ServerConfig{old})
	defer manager.Shutdown(t.Context())
	tool := NewMCPTool(&Client{config: old}, "host", "", &ToolInfo{Name: "echo"})
	args := map[string]any{"value": "payload"}
	requirement := tool.PermissionRequirement(args)
	grant := requirement.BindApproval(owner)
	if err := old.checkSDKToolPolicy(grant, "echo", args); err != nil {
		t.Fatal(err)
	}
	replacement := sdkTestConfig(t, owner, "host")
	replacement.Timeout = time.Hour
	result, err := manager.ReplaceSDKServers(owner, []*ServerConfig{replacement})
	if err != nil || len(result.Added) != 0 || len(result.Removed) != 0 || result.Configs[0] != old || old.Timeout != time.Second {
		t.Fatal(result, err)
	}
	if requirement.Valid() || tool.ServerPermissionDecision() != "" {
		t.Fatal("set without tools failed to clear policy/revoke old approvals")
	}
	if err := old.checkSDKToolPolicy(owner, "echo", args); err != nil {
		t.Fatal("cleared policy still requires backend grant", err)
	}
	ask := sdkTestConfig(t, owner, "host")
	if err := ask.SetSDKToolPolicies(json.RawMessage(`[{"name":"echo","permission_policy":"always_ask"}]`)); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.AddSDKServers(owner, []*ServerConfig{ask}); err != nil {
		t.Fatal(err)
	}
	staleGrant := tool.PermissionRequirement(args).BindApproval(owner)
	deny := sdkTestConfig(t, owner, "host")
	if err := deny.SetSDKToolPolicies(json.RawMessage(`[{"name":"echo","permission_policy":"always_deny"}]`)); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.ReplaceSDKServers(owner, []*ServerConfig{deny}); err != nil {
		t.Fatal(err)
	}
	if err := old.checkSDKToolPolicy(staleGrant, "echo", args); err == nil {
		t.Fatal("old grant authorized replaced deny policy")
	}
	if _, err := manager.AddSDKServers(owner, []*ServerConfig{ask}); err != nil || tool.ServerPermissionDecision() != "deny" {
		t.Fatal("initialize weakened a set policy", err)
	}
	if _, err := manager.ReplaceSDKServers(owner, []*ServerConfig{ask}); err != nil || tool.ServerPermissionDecision() != "ask" {
		t.Fatal("set could not replace deny with ask", err)
	}
}

func TestSDKMCPSetRejectsWholeInvalidBatch(t *testing.T) {
	owner, foreignOwner := sdkSetOwner(t), sdkSetOwner(t)
	old := sdkTestConfig(t, owner, "old")
	native := &ServerConfig{Name: "native"}
	manager := NewManager([]*ServerConfig{old, native})
	defer manager.Shutdown(t.Context())
	for _, candidates := range [][]*ServerConfig{
		{sdkTestConfig(t, owner, "new"), sdkTestConfig(t, owner, "native")},
		{sdkTestConfig(t, owner, "new"), sdkTestConfig(t, foreignOwner, "foreign")},
		{sdkTestConfig(t, owner, "new"), sdkTestConfig(t, owner, "new")},
		{nil},
	} {
		if _, err := manager.ReplaceSDKServers(owner, candidates); err == nil {
			t.Fatal("invalid batch accepted")
		}
		if live, ok := manager.GetServerConfig("old"); !ok || live != old || old.CheckReady(owner) != nil {
			t.Fatal("invalid batch changed old catalog")
		}
		if len(manager.GetAllServerConfigs()) != 2 {
			t.Fatal("invalid batch partially published")
		}
	}
	if _, err := manager.ReplaceSDKServers(t.Context(), nil); err == nil {
		t.Fatal("set without host ownership accepted")
	}
	canceled, cancel := context.WithCancel(owner)
	cancel()
	if _, err := manager.ReplaceSDKServers(canceled, nil); err == nil || old.CheckReady(owner) != nil {
		t.Fatal("canceled set changed authority", err)
	}
}

func TestSDKMCPReconnectCancelsOldHandshake(t *testing.T) {
	started := make(chan struct{})
	oldCanceled := make(chan struct{})
	var firstInit sync.Once
	owner := ContextWithSDKConnection(t.Context(), func(ctx context.Context, request map[string]any) (json.RawMessage, error) {
		message := sdkTestRequest(request)
		if message.Method == MethodInitialize {
			first := false
			firstInit.Do(func() { first = true })
			if first {
				close(started)
				<-ctx.Done()
				close(oldCanceled)
				return nil, ctx.Err()
			}
			return sdkTestResponse(message, InitializeResult{
				ProtocolVersion: ProtocolVersion, ServerInfo: &ServerInfo{Name: "new generation"},
			}), nil
		}
		return sdkTestResponse(message, ListToolsResult{}), nil
	})
	original := sdkTestConfig(t, owner, "host")
	manager := NewManager([]*ServerConfig{original})
	defer manager.Shutdown(t.Context())
	ctx, cancel := context.WithTimeout(owner, 5*time.Second)
	defer cancel()
	old := make(chan error, 1)
	go func() { old <- manager.ConnectSDKServer(ctx, original) }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("initial handshake never started")
	}
	if _, err := manager.RotateSDKServer(sdkSetOwner(t), "host", nil); err == nil {
		t.Fatal("foreign owner rotated the server")
	}
	current, err := manager.RotateSDKServer(ctx, "host", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.ConnectSDKServer(ctx, current); err != nil {
		t.Fatal("replacement waited on the old handshake", err)
	}
	select {
	case <-oldCanceled:
	case <-ctx.Done():
		t.Fatal("old exchange was not canceled")
	}
	if err := <-old; err == nil || original.CheckReady(ctx) == nil || manager.RemoveSDKServer(original) {
		t.Fatal("old generation kept authority", err)
	}
	status := manager.SDKServerStatuses(ctx)
	if len(status) != 1 || status[0].Status != "connected" || status[0].ServerInfo.Name != "new generation" {
		t.Fatal(status)
	}
}

func TestSDKMCPSetAdoptsLaunchServerAndFencesReplacement(t *testing.T) {
	owner := sdkSetOwner(t)
	newServer := func(name, data string) *ServerConfig {
		t.Helper()
		cfg, err := NewSDKExternalServerConfig(owner, name, t.TempDir(), json.RawMessage(data))
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	old := newServer("launch", `{"type":"http","url":"https://example.invalid/mcp","tools":[{"name":"echo","permission_policy":"always_ask"}]}`)
	configured := &ServerConfig{Name: "configured", Transport: "stdio", BuiltIn: true}
	manager := NewManager([]*ServerConfig{old, configured})
	defer manager.Shutdown(t.Context())
	set := func(candidates ...*ServerConfig) *SDKServerSetResult {
		t.Helper()
		result, err := manager.ReplaceSDKServers(owner, candidates)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	if result := set(); len(result.Removed) != 0 || old.CheckReady(owner) != nil {
		t.Fatal("omitted launch server was removed", result)
	}
	tool := NewMCPTool(&Client{config: old}, old.Name, "", &ToolInfo{Name: "echo"})
	approval := tool.PermissionRequirement(nil)
	updated := newServer("launch", `{"type":"http","url":"https://example.invalid/mcp","tools":[{"name":"echo","permission_policy":"always_allow","org_max_permission":"blocked"}]}`)
	conflict := newServer("configured", `{"type":"stdio","command":"never-executed"}`)
	result := set(updated, conflict)
	if len(result.Added) != 1 || result.Added[0] != "launch" || len(result.Removed) != 0 || result.Errors["configured"] == "" {
		t.Fatal(result)
	}
	if approval.Valid() || old.CheckReady(owner) == nil || manager.RemoveSDKServer(old) {
		t.Fatal("replaced generation retained authority")
	}
	if cfg, _ := manager.GetServerConfig("configured"); cfg != configured {
		t.Fatal("refused name displaced configured server")
	}
	if policy, _ := updated.sdk.policySnapshot("echo"); policy != "deny" {
		t.Fatal("external permission ceiling was ignored")
	}
	if result := set(); len(result.Removed) != 1 || result.Removed[0] != "launch" || updated.CheckReady(owner) == nil {
		t.Fatal("adopted server was not removed", result)
	}
}
