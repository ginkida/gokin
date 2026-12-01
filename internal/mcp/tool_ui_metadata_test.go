package mcp

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestMCPToolUIVisibilityRevokesOldWrapper(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	configuration := &ServerConfig{Name: "widget", Transport: "http"}
	manager := NewManager([]*ServerConfig{configuration})
	defer manager.Shutdown(context.Background())
	transport := newFakeTransport()
	client := newClientWithTransport(ctx, configuration, transport)
	client.mu.Lock()
	client.initialized = true
	client.mu.Unlock()
	retained := NewMCPTool(client, configuration.Name, "", &ToolInfo{Name: "update"})
	manager.mu.Lock()
	manager.clients[configuration.Name] = client
	manager.tools = append(manager.tools, retained)
	manager.mu.Unlock()

	refreshed := make(chan error, 1)
	go func() { refreshed <- manager.RefreshTools(ctx, configuration.Name) }()
	select {
	case request := <-transport.sent:
		if request.Method != MethodToolsList {
			t.Fatalf("unexpected request %v", request)
		}
		transport.incoming <- &JSONRPCMessage{ID: request.ID, Result: json.RawMessage(
			`{"tools":[{"name":"update","inputSchema":{"type":"object"},"_meta":{"ui":{"visibility":["app"]}}}]}`)}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err := <-refreshed; err != nil {
		t.Fatal(err)
	}
	if tools := manager.GetTools(); len(tools) != 0 {
		t.Fatal("app-only tool remained visible to the model")
	}
	status := manager.SDKServerStatuses(ctx)
	if len(status) != 1 || len(status[0].Tools) != 1 ||
		string(status[0].Tools[0].Meta["ui"]) != `{"visibility":["app"]}` {
		t.Fatalf("app-only metadata missing from SDK status: %+v", status)
	}
	status[0].Tools[0].Meta["ui"][0] = '!'
	if string(manager.SDKServerStatuses(ctx)[0].Tools[0].Meta["ui"]) != `{"visibility":["app"]}` {
		t.Fatal("SDK snapshot shared its metadata with the backend")
	}
	outcome, err := retained.Execute(ctx, nil)
	if err != nil || outcome.Success || !strings.Contains(outcome.Error, "unavailable to the model") {
		t.Fatalf("old wrapper dispatched after visibility change: %+v, %v", outcome, err)
	}
	select {
	case request := <-transport.sent:
		t.Fatalf("app-only tool generated a request: %v", request)
	default:
	}
}
