package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"
)

func sdkTestRequest(request map[string]any) *JSONRPCMessage {
	var message JSONRPCMessage
	_ = decodeRPC(request["message"].(json.RawMessage), &message)
	return &message
}

func sdkTestResponse(message *JSONRPCMessage, result any) json.RawMessage {
	data, _ := json.Marshal(map[string]any{"mcp_response": map[string]any{"jsonrpc": "2.0", "id": message.ID, "result": result}})
	return data
}

func sdkTestConfig(t *testing.T, ctx context.Context, name string) *ServerConfig {
	t.Helper()
	cfg, err := NewSDKServerConfig(ctx, name, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestSDKMCPNativeHandshakeAndReverseNotification(t *testing.T) {
	var base context.Context
	notified := make(chan struct{}, 1)
	base = ContextWithSDKConnection(t.Context(), func(ctx context.Context, request map[string]any) (json.RawMessage, error) {
		message := sdkTestRequest(request)
		if request["server_name"] != "host" {
			return nil, fmt.Errorf("wrong server")
		}
		switch message.Method {
		case MethodInitialize:
			_, err := DeliverSDKMessage(base, json.RawMessage(`{"subtype":"mcp_message","server_name":"host","message":{"jsonrpc":"2.0","method":"notifications/message","params":{"level":"info","data":"during init"}}}`))
			if err != nil {
				return nil, err
			}
			select {
			case <-notified:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return sdkTestResponse(message, map[string]any{"protocolVersion": ProtocolVersion, "serverInfo": map[string]any{"name": "host", "version": "1"}, "capabilities": map[string]any{"tools": map[string]any{}}}), nil
		case MethodToolsList:
			return sdkTestResponse(message, map[string]any{"tools": []any{map[string]any{"name": "echo", "inputSchema": map[string]any{"type": "object", "required": []string{"value"}, "properties": map[string]any{"value": map[string]any{"type": "string"}}}}}}), nil
		case MethodToolsCall:
			return sdkTestResponse(message, map[string]any{"content": []any{map[string]any{"type": "text", "text": "actual reply"}}}), nil
		default:
			return sdkTestResponse(&JSONRPCMessage{ID: 0}, map[string]any{}), nil
		}
	})
	client, err := NewClient(base, sdkTestConfig(t, base, "host"))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	client.SetNotificationHandler(func(method string, params any) {
		if method == "notifications/message" {
			notified <- struct{}{}
		}
	})
	ctx, cancel := context.WithTimeout(base, 2*time.Second)
	defer cancel()
	if err := client.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	list, err := client.ListTools(ctx)
	if err != nil || len(list) != 1 {
		t.Fatal(list, err)
	}
	tool := NewMCPTool(client, "host", "", list[0])
	if err := tool.Validate(map[string]any{"value": 42}); err == nil {
		t.Fatal("invalid MCP argument accepted")
	}
	result, err := tool.Execute(ctx, map[string]any{"value": "payload"})
	if err != nil || !result.Success || !strings.Contains(result.Content, "actual reply") {
		t.Fatal(result, err)
	}
	if tool.Name() != "mcp__host__echo" || tool.PermissionMCPServer().Source != "sdk" {
		t.Fatal(tool.Name(), tool.PermissionMCPServer())
	}
}

func TestSDKMCPTransportGenerationAndCancellationIDs(t *testing.T) {
	var firstID any
	var cancelID any
	mode := "first"
	ctx := ContextWithSDKConnection(t.Context(), func(ctx context.Context, request map[string]any) (json.RawMessage, error) {
		message := sdkTestRequest(request)
		if message.IsNotification() {
			cancelID = message.Params.(map[string]any)["requestId"]
			return sdkTestResponse(&JSONRPCMessage{ID: 0}, map[string]any{}), nil
		}
		if mode == "first" {
			firstID = message.ID
		} else {
			message.ID = firstID
		}
		return sdkTestResponse(message, map[string]any{"ok": true}), nil
	})
	cfg := sdkTestConfig(t, ctx, "host")
	transport, err := newSDKTransport(cfg)
	if err != nil {
		t.Fatal(err)
	}
	first := transport.(*sdkTransport)
	if err := first.SendContext(ctx, &JSONRPCMessage{ID: int64(1), Method: "ping"}); err != nil {
		t.Fatal(err)
	}
	message, err := first.Receive()
	if err != nil || !sameJSONRPCID(message.ID, int64(1)) {
		t.Fatal(message, err)
	}
	if err := first.SendContext(ctx, &JSONRPCMessage{Method: "notifications/cancelled", Params: map[string]any{"requestId": int64(1)}}); err != nil {
		t.Fatal(err)
	}
	if cancelID != firstID {
		t.Fatal("cancellation lost wire identity", cancelID, firstID)
	}
	mode = "late"
	replacement, err := newSDKTransport(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer replacement.Close()
	if _, err := first.Receive(); err != io.EOF {
		t.Fatal("replaced transport still live", err)
	}
	if err := replacement.(interface {
		SendContext(context.Context, *JSONRPCMessage) error
	}).SendContext(ctx, &JSONRPCMessage{ID: int64(1), Method: "ping"}); err == nil {
		t.Fatal("late old reply satisfied new request")
	}
	if len(replacement.(*sdkTransport).queue) != 0 {
		t.Fatal("unrelated response entered client queue")
	}
}

func TestSDKMCPRejectsMalformedReplyAndUnsolicitedResponse(t *testing.T) {
	for _, reply := range []string{`{}`, `{"mcp_response":{"jsonrpc":"1.0","id":1,"result":{}}}`, `{"mcp_response":{"jsonrpc":"2.0","id":1,"result":{},"error":{"code":-1,"message":"bad"}}}`, `{"mcp_response":{"jsonrpc":"2.0","id":1,"result":{},"result":{}}}`, `{"mcp_response":null}`} {
		ctx := ContextWithSDKConnection(t.Context(), func(context.Context, map[string]any) (json.RawMessage, error) { return json.RawMessage(reply), nil })
		transport, err := newSDKTransport(sdkTestConfig(t, ctx, "host"))
		if err != nil {
			t.Fatal(err)
		}
		if err := transport.Send(&JSONRPCMessage{ID: 1, Method: "ping"}); err == nil {
			t.Fatal("malformed reply accepted", reply)
		}
		if _, err := DeliverSDKMessage(ctx, json.RawMessage(`{"subtype":"mcp_message","server_name":"host","message":{"jsonrpc":"2.0","id":1,"result":{}}}`)); err == nil {
			t.Fatal("uncorrelated response accepted")
		}
		_ = transport.Close()
	}
}

func TestSDKMCPTransportQueueLimitsAndClose(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	ctx = ContextWithSDKConnection(ctx, func(context.Context, map[string]any) (json.RawMessage, error) { return json.RawMessage(`{}`), nil })
	transport, err := newSDKTransport(sdkTestConfig(t, ctx, "host"))
	if err != nil {
		t.Fatal(err)
	}
	raw := json.RawMessage(`{"subtype":"mcp_message","server_name":"host","message":{"jsonrpc":"2.0","method":"notifications/message","params":{}}}`)
	for range maxHTTPQueuedMessages {
		if _, err := DeliverSDKMessage(ctx, raw); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := DeliverSDKMessage(ctx, raw); err == nil {
		t.Fatal("unbounded queue")
	}
	for range maxHTTPQueuedMessages {
		if _, err := transport.Receive(); err != nil {
			t.Fatal(err)
		}
	}
	if transport.(*sdkTransport).queuedBytes != 0 {
		t.Fatal("queue budget was not released")
	}
	cancel()
	if _, err := transport.Receive(); err != io.EOF {
		t.Fatal(err)
	}
	if _, err := DeliverSDKMessage(ctx, raw); err == nil {
		t.Fatal("closed connection accepted input")
	}
	_ = transport.Close()
}

func TestSDKMCPRegistrationsPreserveOwnershipAndLimits(t *testing.T) {
	noop := func(context.Context, map[string]any) (json.RawMessage, error) { return json.RawMessage(`{}`), nil }
	first := ContextWithSDKConnection(t.Context(), noop)
	second := ContextWithSDKConnection(t.Context(), noop)
	m := NewManager([]*ServerConfig{{Name: "native", Transport: "stdio", Command: "not-executed"}})
	defer m.Shutdown(t.Context())
	if _, err := m.AddSDKServers(first, []*ServerConfig{sdkTestConfig(t, first, "new"), sdkTestConfig(t, first, "native")}); err == nil {
		t.Fatal("native server replaced")
	}
	if _, ok := m.GetServerConfig("new"); ok {
		t.Fatal("failed batch partially committed")
	}
	cfg := sdkTestConfig(t, first, "new")
	if _, err := m.AddSDKServers(first, []*ServerConfig{cfg}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.AddSDKServers(second, []*ServerConfig{sdkTestConfig(t, second, "new")}); err == nil {
		t.Fatal("other connection took ownership")
	}
	if taskFingerprint(cfg) == taskFingerprint(sdkTestConfig(t, second, "new")) {
		t.Fatal("SDK authority reused task fingerprint")
	}
	if !m.RemoveSDKServer(cfg) || cfg.CheckReady(first) == nil {
		t.Fatal("removed config retained authority")
	}
	replacement := sdkTestConfig(t, first, "new")
	if _, err := m.AddSDKServers(first, []*ServerConfig{replacement}); err != nil {
		t.Fatal(err)
	}
	if m.RemoveSDKServer(cfg) {
		t.Fatal("old owner removed replacement")
	}
	configs := []*ServerConfig{}
	for i := range 128 {
		configs = append(configs, sdkTestConfig(t, first, fmt.Sprintf("extra%d", i)))
	}
	if _, err := m.AddSDKServers(first, configs); err == nil {
		t.Fatal("unbounded SDK server registrations")
	}
	if _, err := NewClient(first, &ServerConfig{Name: "forged", Transport: "sdk"}); err == nil {
		t.Fatal("serialized transport forged SDK authority")
	}
}

func TestSDKMCPClientOutlivesInitJobAndClosesWithConnection(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ctx = ContextWithSDKConnection(ctx, func(ctx context.Context, request map[string]any) (json.RawMessage, error) {
		message := sdkTestRequest(request)
		result := any(map[string]any{})
		switch message.Method {
		case MethodInitialize:
			result = map[string]any{"protocolVersion": ProtocolVersion, "serverInfo": map[string]any{"name": "host", "version": "1"}}
		case MethodToolsList:
			result = map[string]any{"tools": []any{}}
		case MethodToolsCall:
			result = map[string]any{"content": []any{map[string]any{"type": "text", "text": "after init"}}}
		}
		if message.IsNotification() {
			message.ID = 0
		}
		return sdkTestResponse(message, result), nil
	})
	m := NewManager(nil)
	defer m.Shutdown(t.Context())
	cfg := sdkTestConfig(t, ctx, "host")
	if _, err := m.AddSDKServers(ctx, []*ServerConfig{cfg}); err != nil {
		t.Fatal(err)
	}
	closed := make(chan struct{})
	WatchSDKServerLifetime(cfg, func() { m.RemoveSDKServer(cfg); close(closed) })
	job, stop := context.WithCancel(ctx)
	if err := m.Connect(job, "host"); err != nil {
		t.Fatal(err)
	}
	stop()
	m.mu.RLock()
	client := m.clients["host"]
	m.mu.RUnlock()
	if result, err := client.CallTool(ctx, "echo", nil); err != nil || len(result.Content) != 1 {
		t.Fatal(result, err)
	}
	cancel()
	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("connection close did not join client cleanup")
	}
	if _, ok := m.GetServerConfig("host"); ok {
		t.Fatal("closed host still registered")
	}
}

func TestSDKMCPCanceledReplyCannotEnterQueue(t *testing.T) {
	var mu sync.Mutex
	started := make(chan struct{})
	ctx := ContextWithSDKConnection(t.Context(), func(ctx context.Context, request map[string]any) (json.RawMessage, error) {
		mu.Lock()
		close(started)
		mu.Unlock()
		<-ctx.Done()
		return sdkTestResponse(sdkTestRequest(request), map[string]any{"late": true}), nil
	})
	transport, err := newSDKTransport(sdkTestConfig(t, ctx, "host"))
	if err != nil {
		t.Fatal(err)
	}
	defer transport.Close()
	call, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- transport.(*sdkTransport).SendContext(call, &JSONRPCMessage{ID: 1, Method: "ping"}) }()
	<-started
	cancel()
	if err := <-done; err == nil {
		t.Fatal("late cancellation reply accepted")
	}
	if len(transport.(*sdkTransport).queue) != 0 {
		t.Fatal("late reply reached native client")
	}
}

func TestSDKMCPShutdownRevokesPrivateConfiguration(t *testing.T) {
	ctx := ContextWithSDKConnection(t.Context(), func(context.Context, map[string]any) (json.RawMessage, error) {
		t.Error("retired config reached host")
		return nil, io.ErrClosedPipe
	})
	m := NewManager(nil)
	cfg := sdkTestConfig(t, ctx, "host")
	if _, err := m.AddSDKServers(ctx, []*ServerConfig{cfg}); err != nil {
		t.Fatal(err)
	}
	WatchSDKServerLifetime(cfg, func() { t.Error("retired config kept a lifetime observer") })
	if err := m.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	if cfg.CheckReady(ctx) == nil {
		t.Fatal("shutdown retained SDK configuration authority")
	}
	if _, err := NewClient(ctx, cfg); err == nil {
		t.Fatal("shutdown config created a new transport")
	}
}
