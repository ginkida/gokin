package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gokin/internal/tools"
)

func writeRPCResult(w http.ResponseWriter, request *JSONRPCMessage, result any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(&JSONRPCMessage{JSONRPC: "2.0", ID: request.ID, Result: result})
}

func discoverResult() map[string]any {
	return map[string]any{"resultType": "complete", "supportedVersions": []any{ModernProtocolVersion}, "capabilities": map[string]any{"tools": map[string]any{}}, "_meta": map[string]any{metaServerInfo: map[string]any{"name": "modern-fixture", "version": "1"}}}
}

func modernHTTPServer(t *testing.T, handle func(http.ResponseWriter, *http.Request, *JSONRPCMessage)) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Error("modern transport used a GET stream")
			w.WriteHeader(405)
			return
		}
		var message JSONRPCMessage
		decoder := json.NewDecoder(r.Body)
		decoder.UseNumber()
		if decoder.Decode(&message) != nil {
			t.Error("invalid client JSON")
			w.WriteHeader(400)
			return
		}
		params, _ := message.Params.(map[string]any)
		metadata, _ := params["_meta"].(map[string]any)
		if metadata[metaProtocolVersion] != ModernProtocolVersion || metadata[metaClientCapabilities] == nil || r.Header.Get("Mcp-Protocol-Version") != ModernProtocolVersion || r.Header.Get("Mcp-Method") != message.Method {
			t.Error("missing or inconsistent per-request protocol metadata")
		}
		if r.Header.Get("Mcp-Session-Id") != "" || r.Header.Get("Last-Event-ID") != "" {
			t.Error("legacy state leaked into a modern request")
		}
		if message.Method == MethodDiscover {
			writeRPCResult(w, &message, discoverResult())
			return
		}
		if message.Method == MethodInitialize || message.Method == MethodInitialized || message.IsResponse() {
			t.Error("modern connection used a legacy handshake or reverse RPC")
			w.WriteHeader(400)
			return
		}
		handle(w, r, &message)
	}))
	t.Cleanup(server.Close)
	return server
}

func connectModernHTTP(t *testing.T, server *httptest.Server, handler ElicitationHandler) *Client {
	t.Helper()
	t.Setenv("MCP_PROTOCOL_NEGOTIATION", "")
	client, err := NewClient(t.Context(), &ServerConfig{Name: "fixture", Transport: "http", URL: server.URL, Timeout: 600 * time.Millisecond, Headers: map[string]string{"Mcp-Session-Id": "must-not-forward", "Mcp-Method": "wrong", "Mcp-Protocol-Version": "wrong"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	client.SetElicitationHandler(handler)
	if err := client.Initialize(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !client.isModern() || client.GetServerInfo().Name != "modern-fixture" {
		t.Fatal("discovery did not initialize a modern connection")
	}
	return client
}

func TestModernHTTPContinuationPreservesStateAndOriginalCall(t *testing.T) {
	const state = "\x00 opaque-state = / 世界\n"
	var calls atomic.Int32
	var firstID atomic.Value
	server := modernHTTPServer(t, func(w http.ResponseWriter, r *http.Request, message *JSONRPCMessage) {
		if message.Method == MethodToolsList {
			writeRPCResult(w, message, map[string]any{"resultType": "complete", "tools": []any{map[string]any{"name": "update"}}})
			return
		}
		params := message.Params.(map[string]any)
		if message.Method != MethodToolsCall || params["name"] != "update" || params["arguments"].(map[string]any)["value"] != "original" {
			t.Error("continuation changed the original call")
		}
		if r.Header.Get("Mcp-Name") != "update" {
			t.Error("standard mirrored name missing")
		}
		metadata := params["_meta"].(map[string]any)
		if metadata[metaClientCapabilities].(map[string]any)["elicitation"] == nil {
			t.Error("interactive capability not declared on the actual request")
		}
		switch calls.Add(1) {
		case 1:
			firstID.Store(fmt.Sprint(message.ID))
			writeRPCResult(w, message, map[string]any{"resultType": "input_required", "requestState": state, "inputRequests": map[string]any{"profile": map[string]any{"method": "elicitation/create", "params": simpleElicitationParams()}}})
		case 2:
			if firstID.Load() == fmt.Sprint(message.ID) || params["requestState"] != state {
				t.Error("retry reused ID or modified opaque state")
			}
			answers, _ := params["inputResponses"].(map[string]any)
			answer, _ := answers["profile"].(map[string]any)
			if answer["action"] != "accept" || answer["content"].(map[string]any)["name"] != "Ada" {
				t.Error("user answer not delivered in inputResponses")
			}
			writeRPCResult(w, message, map[string]any{"resultType": "input_required", "requestState": "next-state"})
		case 3:
			if params["requestState"] != "next-state" || params["inputResponses"] != nil {
				t.Error("previous input responses leaked into another round")
			}
			writeRPCResult(w, message, map[string]any{"resultType": "complete", "content": []any{map[string]any{"type": "text", "text": "finished"}}})
		default:
			t.Error("operation replayed")
			w.WriteHeader(500)
		}
	})
	client := connectModernHTTP(t, server, func(ctx context.Context, server string, _ *ElicitationRequest) (*ElicitationResult, error) {
		if server != "fixture" {
			t.Error("elicitation used untrusted server display identity")
		}
		select {
		case <-time.After(850 * time.Millisecond):
			return &ElicitationResult{Action: "accept", Content: map[string]any{"name": "Ada"}}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	result, err := client.CallTool(ctx, "update", map[string]any{"value": "original"})
	if err != nil || len(result.Content) != 1 || result.Content[0].Text != "finished" || calls.Load() != 3 {
		t.Fatalf("continuation failed: %+v, %v, calls=%d", result, err, calls.Load())
	}
}

func TestModernHTTPMirrorsHeadersAndRejectsInvalidTools(t *testing.T) {
	var called atomic.Int32
	server := modernHTTPServer(t, func(w http.ResponseWriter, r *http.Request, message *JSONRPCMessage) {
		if message.Method == MethodToolsList {
			var result any
			_ = json.Unmarshal([]byte(`{"resultType":"complete","tools":[
			{"name":"更新","inputSchema":{"type":"object","properties":{"scope":{"type":"object","properties":{"region":{"type":"string","x-mcp-header":"Region"}}},"count":{"type":"integer","x-mcp-header":"Count"},"active":{"type":"boolean","x-mcp-header":"Active"},"optional":{"type":"string","x-mcp-header":"Optional"}}}},
			{"name":"valid-data-key","inputSchema":{"type":"object","$defs":{"x-mcp-header":{"type":"string"}},"properties":{"opaque":{"type":"object","default":{"x-mcp-header":"ordinary data"}}}}},
			{"name":"invalid-duplicate","inputSchema":{"type":"object","properties":{"a":{"type":"string","x-mcp-header":"Tenant"},"b":{"type":"string","x-mcp-header":"tenant"}}}},
			{"name":"invalid-array","inputSchema":{"type":"object","properties":{"a":{"type":"array","items":{"type":"string","x-mcp-header":"Bad"}}}}},
			{"name":"invalid-composition","inputSchema":{"type":"object","anyOf":[{"properties":{"a":{"type":"string","x-mcp-header":"Bad"}}}]}},
			{"name":"invalid-number","inputSchema":{"type":"object","properties":{"a":{"type":"number","x-mcp-header":"Bad"}}}}
		]}`), &result)
			writeRPCResult(w, message, result)
			return
		}
		called.Add(1)
		if r.Header.Get("Mcp-Name") != "=?base64?5pu05paw?=" || r.Header.Get("Mcp-Param-Region") != "=?base64?SGVsbG8sIOS4lueVjA==?=" || r.Header.Get("Mcp-Param-Count") != "42" || r.Header.Get("Mcp-Param-Active") != "false" || r.Header.Get("Mcp-Param-Optional") != "" {
			t.Errorf("mirrored headers incorrect: %v", r.Header)
		}
		writeRPCResult(w, message, map[string]any{"resultType": "complete", "content": []any{}})
	})
	client := connectModernHTTP(t, server, nil)
	listed, err := client.ListTools(t.Context())
	if err != nil || len(listed) != 2 || listed[0].Name != "更新" || listed[1].Name != "valid-data-key" {
		t.Fatalf("invalid annotations did not exclude only invalid tools: %+v, %v", listed, err)
	}
	args := map[string]any{"scope": map[string]any{"region": "Hello, 世界"}, "count": 42, "active": false, "optional": nil}
	if _, err := client.CallTool(t.Context(), "更新", args); err != nil {
		t.Fatal(err)
	}
	args["count"] = json.Number("9007199254740992")
	if _, err := client.CallTool(t.Context(), "更新", args); err == nil || called.Load() != 1 {
		t.Fatal("unsafe mirrored integer reached the server")
	}
	if _, err := client.CallTool(t.Context(), "invalid-number", nil); err == nil || called.Load() != 1 {
		t.Fatal("excluded tool could still execute")
	}
	for original, expected := range map[string]string{" padded ": "=?base64?IHBhZGRlZCA=?=", "line1\nline2": "=?base64?bGluZTEKbGluZTI=?=", "=?base64?literal?=": "=?base64?PT9iYXNlNjQ/bGl0ZXJhbD89?="} {
		if encodeMCPHeader(original) != expected {
			t.Error("unsafe header was not encoded unambiguously")
		}
	}
}

func TestModernHTTPRecognizedErrorsNeverDowngrade(t *testing.T) {
	t.Setenv("MCP_PROTOCOL_NEGOTIATION", "")
	for _, entry := range []struct {
		status  int
		code    int
		wrongID bool
	}{
		{http.StatusBadRequest, -32020, false},
		{http.StatusBadRequest, -32021, false},
		{http.StatusBadRequest, -32022, false},
		{http.StatusBadRequest, -32602, true},
		{http.StatusInternalServerError, -32020, false},
		{http.StatusInternalServerError, -32602, true},
	} {
		t.Run(fmt.Sprintf("%d/%d", entry.status, entry.code), func(t *testing.T) {
			code := entry.code
			var initializes atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request JSONRPCMessage
				_ = json.NewDecoder(r.Body).Decode(&request)
				if request.Method == MethodInitialize {
					initializes.Add(1)
				}
				if entry.wrongID {
					request.ID = "unrelated-response"
				}
				w.WriteHeader(entry.status)
				_ = json.NewEncoder(w).Encode(&JSONRPCMessage{JSONRPC: "2.0", ID: request.ID, Error: &Error{Code: code, Message: "private details", Data: map[string]any{"supported": []string{"2099-01-01"}}}})
			}))
			t.Cleanup(server.Close)
			client, err := NewClient(t.Context(), &ServerConfig{Name: "incompatible", Transport: "http", URL: server.URL, Timeout: time.Second})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = client.Close() })
			if err := client.Initialize(t.Context()); err == nil || initializes.Load() != 0 || strings.Contains(err.Error(), "private") {
				t.Fatalf("modern error downgraded or leaked: %v", err)
			}
		})
	}
}

func TestModernHTTPDoesNotResumeOrReplayDisconnectedPOST(t *testing.T) {
	var calls atomic.Int32
	server := modernHTTPServer(t, func(w http.ResponseWriter, r *http.Request, message *JSONRPCMessage) {
		if message.Method == MethodToolsList {
			writeRPCResult(w, message, map[string]any{"tools": []any{}})
			return
		}
		calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "id: not-resumable\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/message\"}\n\n")
	})
	client := connectModernHTTP(t, server, nil)
	if _, err := client.CallTool(t.Context(), "mutate", nil); err == nil || calls.Load() != 1 {
		t.Fatal("disconnected modern request was replayed or treated as completed")
	}
}

func TestModernInputValidationCancellationAndUnknownResult(t *testing.T) {
	for _, kind := range []string{"undeclared", "malformed-state", "task", "decline", "cancel-parent", "url", "headless"} {
		t.Run(kind, func(t *testing.T) {
			var calls, prompts atomic.Int32
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			server := modernHTTPServer(t, func(w http.ResponseWriter, r *http.Request, message *JSONRPCMessage) {
				if message.Method == MethodToolsList {
					writeRPCResult(w, message, map[string]any{"tools": []any{}})
					return
				}
				call := calls.Add(1)
				if call == 2 && kind == "url" {
					params := message.Params.(map[string]any)
					if params["inputResponses"].(map[string]any)["needed"].(map[string]any)["action"] != "accept" {
						t.Error("URL consent missing")
					}
					writeRPCResult(w, message, map[string]any{"resultType": "complete", "content": []any{}})
					return
				}
				input := map[string]any{"method": "elicitation/create", "params": simpleElicitationParams()}
				result := map[string]any{"resultType": "input_required", "inputRequests": map[string]any{"needed": input}}
				switch kind {
				case "undeclared":
					input["method"] = "sampling/createMessage"
				case "malformed-state":
					result["requestState"] = map[string]any{"not": "opaque string"}
				case "task":
					result = map[string]any{"resultType": "task", "taskId": "not-negotiated"}
				case "url":
					input["params"] = map[string]any{"mode": "url", "url": "https://example.com/authorize", "message": "Authorize"}
				}
				writeRPCResult(w, message, result)
			})
			client := connectModernHTTP(t, server, func(inputCtx context.Context, _ string, request *ElicitationRequest) (*ElicitationResult, error) {
				prompts.Add(1)
				if kind == "cancel-parent" {
					cancel()
					<-inputCtx.Done()
					return &ElicitationResult{Action: "accept", Content: map[string]any{"name": "late"}}, nil
				}
				if kind == "url" {
					if !request.ConfirmContinuation || request.ElicitationID != "" {
						t.Error("modern URL still requires legacy completion ID")
					}
					return &ElicitationResult{Action: "accept"}, nil
				}
				return &ElicitationResult{Action: "decline"}, nil
			})
			if kind == "headless" {
				ctx, _ = tools.ContextWithHeadlessPermissions(ctx, false, "default")
			}
			_, err := client.CallTool(ctx, "operation", nil)
			if kind == "url" {
				if err != nil || calls.Load() != 2 {
					t.Fatal(err)
				}
				return
			}
			if err == nil {
				t.Fatal("incomplete/invalid result was treated as completed")
			}
			if kind == "decline" {
				if calls.Load() != 2 || prompts.Load() != 1 {
					t.Fatal("declined operation repeatedly asked for input")
				}
			} else if calls.Load() != 1 {
				t.Fatal("unsafe continuation sent")
			}
			if (kind == "headless" || kind == "undeclared" || kind == "task" || kind == "malformed-state") && prompts.Load() != 0 {
				t.Fatal("invalid or unsupported request reached the human")
			}
		})
	}
}

func TestModernStdioDiscoveryContinuationAndSubscription(t *testing.T) {
	if os.Getenv("GOKIN_TEST_MODERN_STDIO") == "1" {
		scanner := bufio.NewScanner(os.Stdin)
		encoder := json.NewEncoder(os.Stdout)
		listenCount := 0
		for scanner.Scan() {
			var message JSONRPCMessage
			if decodeRPC(scanner.Bytes(), &message) != nil {
				os.Exit(2)
			}
			if message.Method == "notifications/cancelled" {
				continue
			}
			if !requestModernVersion(&message) {
				os.Exit(3)
			}
			params := message.Params.(map[string]any)
			result := map[string]any{"resultType": "complete"}
			switch message.Method {
			case MethodDiscover:
				result = discoverResult()
			case MethodSubscriptionsListen:
				listenCount++
				metadata := map[string]any{metaSubscriptionID: message.ID}
				_ = encoder.Encode(&JSONRPCMessage{JSONRPC: "2.0", Method: "notifications/subscriptions/acknowledged", Params: map[string]any{"_meta": metadata, "notifications": map[string]any{"toolsListChanged": true}}})
				if listenCount == 1 {
					_ = encoder.Encode(&JSONRPCMessage{JSONRPC: "2.0", Method: "notifications/cancelled", Params: map[string]any{"requestId": message.ID}})
					continue
				}
				_ = encoder.Encode(&JSONRPCMessage{JSONRPC: "2.0", Method: "notifications/tools/list_changed", Params: map[string]any{"_meta": metadata}})
				continue
			case MethodToolsCall:
				if params["inputResponses"] == nil {
					result = map[string]any{"resultType": "input_required", "requestState": "stdio-opaque", "inputRequests": map[string]any{"form": map[string]any{"method": "elicitation/create", "params": simpleElicitationParams()}}}
				} else {
					if params["requestState"] != "stdio-opaque" {
						os.Exit(4)
					}
					result["content"] = []any{map[string]any{"type": "text", "text": "stdio-modern-finished"}}
				}
			default:
				os.Exit(5)
			}
			_ = encoder.Encode(&JSONRPCMessage{JSONRPC: "2.0", ID: message.ID, Result: result})
		}
		os.Exit(0)
	}
	t.Setenv("MCP_PROTOCOL_NEGOTIATION", "")
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	client, err := NewClient(t.Context(), &ServerConfig{Name: "stdio-modern", Transport: "stdio", Command: executable, Args: []string{"-test.run=^TestModernStdioDiscoveryContinuationAndSubscription$"}, Env: map[string]string{"GOKIN_TEST_MODERN_STDIO": "1"}, Timeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	client.SetElicitationHandler(func(context.Context, string, *ElicitationRequest) (*ElicitationResult, error) {
		return &ElicitationResult{Action: "accept", Content: map[string]any{"name": "Ada"}}, nil
	})
	changed := make(chan struct{}, 1)
	client.SetNotificationHandler(func(method string, _ any) {
		if method == "notifications/tools/list_changed" {
			changed <- struct{}{}
		}
	})
	if err := client.Initialize(t.Context()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-changed:
	case <-time.After(3 * time.Second):
		t.Fatal("stdio subscription did not deliver")
	}
	result, err := client.CallTool(t.Context(), "operation", nil)
	if err != nil || len(result.Content) != 1 || result.Content[0].Text != "stdio-modern-finished" {
		t.Fatalf("stdio continuation: %+v, %v", result, err)
	}
}

func TestModernHTTPSubscriptionReconnectsWithFreshIDAndFilter(t *testing.T) {
	var streams atomic.Int32
	var ids sync.Map
	server := modernHTTPServer(t, func(w http.ResponseWriter, r *http.Request, message *JSONRPCMessage) {
		if message.Method != MethodSubscriptionsListen {
			writeRPCResult(w, message, map[string]any{"resultType": "complete"})
			return
		}
		if _, loaded := ids.LoadOrStore(fmt.Sprint(message.ID), true); loaded {
			t.Error("subscription reconnect reused ID")
		}
		index := streams.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		writeEvent := func(method string, params map[string]any) {
			data, _ := json.Marshal(&JSONRPCMessage{JSONRPC: "2.0", Method: method, Params: params})
			fmt.Fprintf(w, "data: %s\n\n", data)
			w.(http.Flusher).Flush()
		}
		metadata := map[string]any{metaSubscriptionID: message.ID}
		writeEvent("notifications/tools/list_changed", map[string]any{"_meta": metadata}) // before ack, must be ignored
		writeEvent("notifications/subscriptions/acknowledged", map[string]any{"_meta": metadata, "notifications": map[string]any{"toolsListChanged": true}})
		writeEvent("notifications/tools/list_changed", map[string]any{"_meta": map[string]any{metaSubscriptionID: "unrelated"}})
		writeEvent("notifications/resources/list_changed", map[string]any{"_meta": metadata}) // unrequested
		writeEvent("notifications/tools/list_changed", map[string]any{"_meta": metadata, "index": index})
		if index == 1 {
			return
		} // abrupt stream drop: re-subscribe via POST, never GET
		<-r.Context().Done()
	})
	client := connectModernHTTP(t, server, nil)
	changed := make(chan any, 8)
	client.SetNotificationHandler(func(method string, params any) { changed <- params.(map[string]any)["index"] })
	for _, expected := range []string{"1", "2"} {
		select {
		case index := <-changed:
			if fmt.Sprint(index) != expected {
				t.Fatalf("unsolicited/unacknowledged notification delivered: %v", index)
			}
		case <-time.After(4 * time.Second):
			t.Fatal("subscription did not reconnect")
		}
	}
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}
	if streams.Load() != 2 {
		t.Fatal("subscription lifetime was not joined")
	}
}

func TestModernConcurrentContinuationsDoNotShareInputsOrCancellation(t *testing.T) {
	var callsA, callsB atomic.Int32
	server := modernHTTPServer(t, func(w http.ResponseWriter, r *http.Request, message *JSONRPCMessage) {
		if message.Method == MethodToolsList {
			writeRPCResult(w, message, map[string]any{"tools": []any{}})
			return
		}
		params := message.Params.(map[string]any)
		job := params["arguments"].(map[string]any)["job"].(string)
		counter := &callsA
		if job == "B" {
			counter = &callsB
		}
		counter.Add(1)
		if params["inputResponses"] == nil {
			input := simpleElicitationParams()
			input["message"] = job
			writeRPCResult(w, message, map[string]any{"resultType": "input_required", "requestState": job, "inputRequests": map[string]any{"same-key": map[string]any{"method": "elicitation/create", "params": input}}})
			return
		}
		answer := params["inputResponses"].(map[string]any)["same-key"].(map[string]any)
		if params["requestState"] != job || answer["content"].(map[string]any)["name"] != job {
			t.Error("parallel calls exchanged state or answers")
		}
		writeRPCResult(w, message, map[string]any{"resultType": "complete", "content": []any{}})
	})
	entered := make(chan string, 2)
	release := make(chan struct{})
	client := connectModernHTTP(t, server, func(ctx context.Context, _ string, input *ElicitationRequest) (*ElicitationResult, error) {
		entered <- input.Message
		select {
		case <-ctx.Done():
		case <-release:
		}
		return &ElicitationResult{Action: "accept", Content: map[string]any{"name": input.Message}}, nil
	})
	if _, err := client.ListTools(t.Context()); err != nil {
		t.Fatal(err)
	}
	ctxA, cancelA := context.WithCancel(t.Context())
	defer cancelA()
	doneA, doneB := make(chan error, 1), make(chan error, 1)
	go func() { _, err := client.CallTool(ctxA, "operation", map[string]any{"job": "A"}); doneA <- err }()
	go func() { _, err := client.CallTool(t.Context(), "operation", map[string]any{"job": "B"}); doneB <- err }()
	for range 2 {
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("parallel input did not start")
		}
	}
	cancelA()
	close(release)
	if err := <-doneA; err == nil {
		t.Fatal("cancelled operation continued")
	}
	if err := <-doneB; err != nil {
		t.Fatal(err)
	}
	if callsA.Load() != 1 || callsB.Load() != 2 {
		t.Fatal("cancellation escaped its call or a mutation was replayed")
	}
}

func TestModernConnectionInvalidationCancelsPendingInput(t *testing.T) {
	client, tr := elicitationClient(t)
	client.mu.Lock()
	client.protocolVersion = ModernProtocolVersion
	client.mu.Unlock()
	entered, stopped := make(chan struct{}), make(chan struct{})
	client.SetElicitationHandler(func(ctx context.Context, _ string, _ *ElicitationRequest) (*ElicitationResult, error) {
		close(entered)
		<-ctx.Done()
		close(stopped)
		return &ElicitationResult{Action: "accept", Content: map[string]any{"name": "late"}}, nil
	})
	done := make(chan error, 1)
	go func() { _, err := client.CallTool(t.Context(), "operation", nil); done <- err }()
	call := readClientSend(t, tr)
	tr.feed(&JSONRPCMessage{ID: call.ID, Result: map[string]any{"resultType": "input_required", "inputRequests": map[string]any{"form": map[string]any{"method": "elicitation/create", "params": simpleElicitationParams()}}}})
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("input not started")
	}
	client.cancelServerRequests()
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("reconnect left a stale prompt alive")
	}
	if err := <-done; err == nil {
		t.Fatal("stale accepted data survived reconnect")
	}
	select {
	case message := <-tr.sent:
		t.Fatalf("stale continuation sent: %+v", message)
	default:
	}
}

func TestModernDirectReconnectDiscoversWithoutLegacyHandshake(t *testing.T) {
	tr := newFakeTransport()
	defer tr.Close()
	client := &Client{ctx: t.Context(), config: &ServerConfig{Name: "modern", Transport: "stdio", Timeout: time.Second}, transport: tr, protocolVersion: ModernProtocolVersion}
	done := make(chan error, 1)
	go func() { done <- client.initializeDirect() }()
	request := readClientSend(t, tr)
	if request.Method != MethodDiscover || !requestModernVersion(request) {
		t.Fatal("modern reconnect fell back to initialize")
	}
	tr.feed(&JSONRPCMessage{ID: request.ID, Result: discoverResult()})
	if err := <-done; err != nil || !client.IsInitialized() {
		t.Fatalf("reconnect failed: %v", err)
	}
}

func TestModernContinuationRoundsAreBoundedAndErrorsOmitState(t *testing.T) {
	client, tr := elicitationClient(t)
	client.mu.Lock()
	client.protocolVersion = ModernProtocolVersion
	client.mu.Unlock()
	done := make(chan error, 1)
	go func() { _, err := client.CallTool(t.Context(), "operation", nil); done <- err }()
	for range 16 {
		call := readClientSend(t, tr)
		tr.feed(&JSONRPCMessage{ID: call.ID, Result: map[string]any{"resultType": "input_required", "requestState": "private-opaque-state"}})
	}
	if err := <-done; err == nil || strings.Contains(err.Error(), "private-opaque-state") {
		t.Fatalf("unbounded continuation or state leak: %v", err)
	}
}

func TestModernRoundLimitDoesNotCollectAnUnusableAnswer(t *testing.T) {
	client, tr := elicitationClient(t)
	client.config.Timeout = 5 * time.Second
	client.mu.Lock()
	client.protocolVersion = ModernProtocolVersion
	client.mu.Unlock()
	var prompts atomic.Int32
	client.SetElicitationHandler(func(context.Context, string, *ElicitationRequest) (*ElicitationResult, error) {
		prompts.Add(1)
		return &ElicitationResult{Action: "accept", Content: map[string]any{"name": "Ada"}}, nil
	})
	done := make(chan error, 1)
	go func() { _, err := client.CallTool(t.Context(), "operation", nil); done <- err }()
	for range 16 {
		call := readClientSend(t, tr)
		tr.feed(&JSONRPCMessage{ID: call.ID, Result: map[string]any{"resultType": "input_required", "inputRequests": map[string]any{"form": map[string]any{"method": "elicitation/create", "params": simpleElicitationParams()}}}})
	}
	if err := <-done; err == nil || prompts.Load() != 15 {
		t.Fatalf("collected input after the last permitted request: prompts=%d err=%v", prompts.Load(), err)
	}
}

func TestModernResourcesAndPromptsContinueWithTheirOwnParameters(t *testing.T) {
	for _, method := range []string{MethodResourcesRead, MethodPromptsGet} {
		t.Run(method, func(t *testing.T) {
			var calls atomic.Int32
			server := modernHTTPServer(t, func(w http.ResponseWriter, r *http.Request, message *JSONRPCMessage) {
				params := message.Params.(map[string]any)
				if message.Method != method {
					t.Error("continuation changed method")
				}
				name := "fixture-prompt"
				if method == MethodResourcesRead {
					name = "fixture://resource"
				}
				if r.Header.Get("Mcp-Name") != name {
					t.Error("resource/prompt name mirror missing")
				}
				if calls.Add(1) == 1 {
					writeRPCResult(w, message, map[string]any{"resultType": "input_required", "requestState": "resource-prompt-state", "inputRequests": map[string]any{"confirm": map[string]any{"method": "elicitation/create", "params": simpleElicitationParams()}}})
					return
				}
				if params["requestState"] != "resource-prompt-state" || params["inputResponses"] == nil {
					t.Error("resource/prompt lost continuation fields")
				}
				if method == MethodResourcesRead {
					if params["uri"] != "fixture://resource" {
						t.Error("resource URI changed")
					}
					writeRPCResult(w, message, map[string]any{"resultType": "complete", "contents": []any{map[string]any{"uri": "fixture://resource", "text": "resource body"}}})
				} else {
					if params["name"] != "fixture-prompt" || params["arguments"].(map[string]any)["topic"] != "original" {
						t.Error("prompt arguments changed")
					}
					writeRPCResult(w, message, map[string]any{"resultType": "complete", "messages": []any{map[string]any{"role": "user", "content": map[string]any{"type": "text", "text": "prompt body"}}}})
				}
			})
			client := connectModernHTTP(t, server, func(context.Context, string, *ElicitationRequest) (*ElicitationResult, error) {
				return &ElicitationResult{Action: "accept", Content: map[string]any{"name": "Ada"}}, nil
			})
			if method == MethodResourcesRead {
				result, err := client.ReadResource(t.Context(), "fixture://resource")
				if err != nil || len(result.Contents) != 1 || result.Contents[0].Text != "resource body" {
					t.Fatalf("resource continuation: %+v %v", result, err)
				}
			} else {
				result, err := client.GetPrompt(t.Context(), "fixture-prompt", map[string]any{"topic": "original"})
				if err != nil || len(result.Messages) != 1 || result.Messages[0].Content.Text != "prompt body" {
					t.Fatalf("prompt continuation: %+v %v", result, err)
				}
			}
		})
	}
}

func TestStdioDiscoverySilenceFallsBackWithoutClosingProcess(t *testing.T) {
	t.Setenv("MCP_PROTOCOL_NEGOTIATION", "")
	tr := newFakeTransport()
	client := newClientWithTransport(t.Context(), &ServerConfig{Name: "legacy-silent", Transport: "stdio", Timeout: 500 * time.Millisecond}, tr)
	t.Cleanup(func() { _ = client.Close() })
	done := make(chan error, 1)
	go func() { done <- client.Initialize(t.Context()) }()
	if request := readClientSend(t, tr); request.Method != MethodDiscover {
		t.Fatal("stdio discovery was not attempted first")
	}
	for {
		request := readClientSend(t, tr)
		if request.Method == "notifications/cancelled" {
			continue
		}
		if request.Method != MethodInitialize {
			t.Fatalf("expected legacy initialize after silent probe: %s", request.Method)
		}
		tr.feed(&JSONRPCMessage{ID: request.ID, Result: InitializeResult{ProtocolVersion: ProtocolVersion, ServerInfo: &ServerInfo{Name: "legacy", Version: "1"}}})
		break
	}
	if request := readClientSend(t, tr); request.Method != MethodInitialized {
		t.Fatal("legacy initialized notification missing")
	}
	if err := <-done; err != nil || client.isModern() {
		t.Fatalf("legacy fallback failed: %v", err)
	}
}

func TestHTTPDiscoveryFallsBackToLegacy(t *testing.T) {
	t.Setenv("MCP_PROTOCOL_NEGOTIATION", "")
	for _, tc := range []struct {
		name   string
		status int
		delay  time.Duration
		budget time.Duration
	}{
		{"slow legacy rejection", http.StatusBadRequest, 1200 * time.Millisecond, 6 * time.Second},
		{"silent probe", 0, 0, 2 * time.Second},
		{"legacy server error", http.StatusInternalServerError, 0, 2 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var discoveries, responses, initializations, notifications atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					w.WriteHeader(http.StatusMethodNotAllowed)
					return
				}
				var request JSONRPCMessage
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Error(err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				switch request.Method {
				case MethodDiscover:
					discoveries.Add(1)
					if tc.status == 0 {
						<-r.Context().Done()
						return
					}
					if tc.delay != 0 {
						select {
						case <-time.After(tc.delay):
						case <-r.Context().Done():
							return
						}
					}
					responses.Add(1)
					w.WriteHeader(tc.status)
					_ = json.NewEncoder(w).Encode(&JSONRPCMessage{JSONRPC: "2.0", ID: request.ID, Error: &Error{Code: -32601, Message: "unknown method"}})
				case MethodInitialize:
					initializations.Add(1)
					writeRPCResult(w, &request, InitializeResult{ProtocolVersion: ProtocolVersion, ServerInfo: &ServerInfo{Name: "legacy"}})
				case MethodInitialized:
					notifications.Add(1)
					w.WriteHeader(http.StatusAccepted)
				default:
					t.Errorf("unexpected MCP method %q", request.Method)
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			defer server.Close()
			ctx, cancel := context.WithTimeout(t.Context(), tc.budget)
			defer cancel()
			client, err := NewClient(ctx, &ServerConfig{Name: "legacy-http", Transport: "http", URL: server.URL, Timeout: 8 * time.Second})
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			if err := client.Initialize(ctx); err != nil {
				t.Fatal(err)
			}
			if !client.IsInitialized() || client.isModern() || discoveries.Load() != 1 || initializations.Load() != 1 || notifications.Load() != 1 {
				t.Fatalf("legacy handshake incomplete: discovery=%d initialize=%d initialized=%d", discoveries.Load(), initializations.Load(), notifications.Load())
			}
			if (responses.Load() == 1) != (tc.status != 0) {
				t.Fatalf("probe ended before the expected reply: responses=%d", responses.Load())
			}
		})
	}
}

func TestForcedLegacySkipsDiscovery(t *testing.T) {
	t.Setenv("MCP_PROTOCOL_NEGOTIATION", "legacy")
	tr := newFakeTransport()
	server := startFakeServer(t, tr, nil)
	defer server.cancel()
	server.SetHandleHook(func(method string) {
		if method == MethodDiscover {
			t.Error("legacy override still probed the server")
		}
	})
	client := newClientWithTransport(t.Context(), &ServerConfig{Name: "legacy", Transport: "stdio", Timeout: time.Second}, tr)
	t.Cleanup(func() { _ = client.Close() })
	if err := client.Initialize(t.Context()); err != nil || client.isModern() {
		t.Fatalf("forced legacy failed: %v", err)
	}
}

func TestStdioDiscoveryAllowsSDKStartupBeyondOneSecond(t *testing.T) {
	t.Setenv("MCP_PROTOCOL_NEGOTIATION", "")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	transport := newFakeTransport()
	client := newClientWithTransport(ctx, &ServerConfig{Name: "slow-modern-sdk", Transport: "stdio", Timeout: 5 * time.Second}, transport)
	t.Cleanup(func() { _ = client.Close() })
	done := make(chan error, 1)
	go func() { done <- client.Initialize(ctx) }()
	request := readClientSend(t, transport)
	if request.Method != MethodDiscover {
		t.Fatal("modern discovery was skipped")
	}
	// Real SDK module loading exceeded the former one-second cap under load.
	// Hold its first reply until after that cap, but within its configured
	// five-second response budget. No legacy initialize should be necessary.
	timer := time.NewTimer(1200 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	transport.feed(&JSONRPCMessage{ID: request.ID, Result: discoverResult()})
	select {
	case err := <-done:
		if err != nil || !client.isModern() {
			t.Fatalf("slow modern startup downgraded: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("discovery did not finish")
	}
}
