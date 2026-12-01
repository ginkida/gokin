package mcp

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestSDKResourceReadDiscardsResponseAfterPause(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	owner := ContextWithSDKConnection(ctx, func(context.Context, map[string]any) (json.RawMessage, error) {
		t.Error("native resource was routed through the SDK MCP host")
		return nil, nil
	})
	local := ContextWithLocalSDKMCPControl(owner)
	configuration := &ServerConfig{Name: "widget", Transport: "http"}
	manager := NewManager([]*ServerConfig{configuration})
	defer manager.Shutdown(context.Background())
	transport := newFakeTransport()
	client := newClientWithTransport(ctx, configuration, transport)
	client.mu.Lock()
	client.initialized = true
	client.mu.Unlock()
	manager.mu.Lock()
	manager.clients[configuration.Name] = client
	manager.mu.Unlock()

	uri := "ui://fixture/widget"
	if result, err := manager.ReadSDKResource(owner, configuration.Name, uri); err == nil || result != nil {
		t.Fatalf("nonlocal request: result=%v error=%v", result, err)
	}
	result := make(chan error, 1)
	go func() {
		contents, err := manager.ReadSDKResource(local, configuration.Name, uri)
		if contents != nil {
			t.Error("resource content escaped after the server was paused")
		}
		result <- err
	}()
	var request *JSONRPCMessage
	select {
	case request = <-transport.sent:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if request.Method != MethodResourcesRead || request.Params != (ReadResourceParams{URI: uri}) {
		t.Fatalf("unexpected resource request: %+v", request)
	}
	if err := manager.SetPaused(configuration.Name, true); err != nil {
		t.Fatal(err)
	}
	transport.incoming <- &JSONRPCMessage{ID: request.ID, Result: map[string]any{
		"contents": []map[string]any{{"uri": uri, "text": "stale fixture"}},
	}}
	select {
	case err := <-result:
		if err == nil || !strings.Contains(err.Error(), "changed during the resource read") {
			t.Fatalf("unexpected read outcome: %v", err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}
