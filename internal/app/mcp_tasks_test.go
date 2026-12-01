package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gokin/internal/chat"
	"gokin/internal/mcp"
	"gokin/internal/tools"
)

func TestMCPBackgroundTasksWiredToAppGoalAndSharedTools(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("MCP_PROTOCOL_NEGOTIATION", "")
	var finish, headless atomic.Bool
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var message mcp.JSONRPCMessage
		if json.NewDecoder(r.Body).Decode(&message) != nil {
			w.WriteHeader(400)
			return
		}
		var result any
		switch message.Method {
		case "server/discover":
			result = map[string]any{"resultType": "complete", "supportedVersions": []string{mcp.ModernProtocolVersion}, "capabilities": map[string]any{"tools": map[string]any{}, "extensions": map[string]any{"io.modelcontextprotocol/tasks": map[string]any{}}}}
		case "tools/list":
			result = map[string]any{"resultType": "complete", "tools": []any{map[string]any{"name": "slow", "inputSchema": map[string]any{"type": "object"}}}}
		case "tools/call":
			calls.Add(1)
			params := message.Params.(map[string]any)
			meta := params["_meta"].(map[string]any)
			caps := meta["io.modelcontextprotocol/clientCapabilities"].(map[string]any)
			extensions, _ := caps["extensions"].(map[string]any)
			_, enabled := extensions["io.modelcontextprotocol/tasks"]
			if enabled == headless.Load() {
				t.Error("app task capability eligibility is wrong")
			}
			if headless.Load() {
				result = map[string]any{"resultType": "complete", "content": []any{map[string]any{"type": "text", "text": "synchronous"}}}
				break
			}
			result = map[string]any{"resultType": "task", "taskId": "remote-app-task", "status": "working", "createdAt": "2026-11-13T00:00:00Z", "lastUpdatedAt": "2026-11-13T00:00:00Z", "ttlMs": nil, "pollIntervalMs": 100}
		case "tasks/get":
			state := map[string]any{"resultType": "complete", "taskId": "remote-app-task", "status": "working", "createdAt": "2026-11-13T00:00:00Z", "lastUpdatedAt": "2026-11-13T00:00:00Z", "ttlMs": nil, "pollIntervalMs": 100}
			if finish.Load() {
				state["status"] = "completed"
				state["result"] = map[string]any{"content": []any{map[string]any{"type": "text", "text": "real completed result"}}}
			}
			result = state
		default:
			_ = json.NewEncoder(w).Encode(&mcp.JSONRPCMessage{JSONRPC: "2.0", ID: message.ID, Error: &mcp.Error{Code: -32601, Message: "unsupported"}})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(&mcp.JSONRPCMessage{JSONRPC: "2.0", ID: message.ID, Result: result})
	}))
	t.Cleanup(server.Close)
	manager := mcp.NewManager([]*mcp.ServerConfig{{Name: "remote", Transport: "http", URL: server.URL, Timeout: time.Second}})
	t.Cleanup(func() { _ = manager.Shutdown(context.Background()) })
	if err := manager.Connect(t.Context(), "remote"); err != nil {
		t.Fatal(err)
	}
	registry := tools.NewRegistry()
	output, stop := tools.NewTaskOutputTool(), tools.NewTaskStopTool()
	_ = registry.Register(output)
	_ = registry.Register(stop)
	program, _ := newCapturingProgram(t)
	app := &App{ctx: t.Context(), session: chat.NewSession(), registry: registry, mcpManager: manager, program: program}
	app.configureMCPTasks(manager)
	result, err := manager.GetTools()[0].Execute(t.Context(), nil)
	if err != nil || !result.Success {
		t.Fatalf("tool: %#v %v", result, err)
	}
	data := result.Data.(map[string]any)
	id := data["task_id"].(string)
	if !app.runningGoalTasks()["mcp:"+id] {
		t.Fatal("goal omitted running remote work")
	}
	listed, err := output.Execute(t.Context(), map[string]any{"action": "list"})
	if err != nil || !strings.Contains(listed.Content, id) {
		t.Fatalf("shared output tool not wired: %#v %v", listed, err)
	}
	headless.Store(true)
	ctx, _ := tools.ContextWithHeadlessPermissions(t.Context(), false, "default")
	if result, err := manager.GetTools()[0].Execute(ctx, nil); err != nil || !result.Success {
		t.Fatalf("headless call: %#v %v", result, err)
	}
	headless.Store(false)
	finish.Store(true)
	wait, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	final, err := manager.TaskRuntime().WaitRemoteTask(wait, id)
	if err != nil || final.Output != "real completed result" || calls.Load() != 2 {
		t.Fatalf("result: %#v %v calls=%d", final, err, calls.Load())
	}
	if app.runningGoalTasks()["mcp:"+id] {
		t.Fatal("goal still waits for terminal task")
	}
	got, _ := output.Execute(t.Context(), map[string]any{"task_id": id})
	if !strings.Contains(got.Content, "real completed result") {
		t.Fatal("actual final result missing")
	}
}
