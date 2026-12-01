package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gokin/internal/hooks"
	"gokin/internal/tools"
)

func TestStdioElicitationSubprocess(t *testing.T) {
	if os.Getenv("GOKIN_TEST_MCP_ELICITATION") == "1" {
		scanner := bufio.NewScanner(os.Stdin)
		encoder := json.NewEncoder(os.Stdout)
		var callID any
		for scanner.Scan() {
			var message JSONRPCMessage
			if decodeRPC(scanner.Bytes(), &message) != nil {
				os.Exit(2)
			}
			switch {
			case message.Method == MethodInitialize:
				_ = encoder.Encode(&JSONRPCMessage{JSONRPC: "2.0", ID: message.ID, Result: InitializeResult{ProtocolVersion: "2025-11-25", ServerInfo: &ServerInfo{Name: "stdio-fixture", Version: "1"}}})
			case message.Method == MethodToolsCall:
				callID = message.ID
				_ = encoder.Encode(&JSONRPCMessage{JSONRPC: "2.0", ID: json.Number("9007199254740993"), Method: "elicitation/create", Params: simpleElicitationParams()})
			case message.IsResponse():
				result, ok := message.Result.(map[string]any)
				if !ok || result["action"] != "accept" || fmt.Sprint(message.ID) != "9007199254740993" {
					os.Exit(3)
				}
				_ = encoder.Encode(&JSONRPCMessage{JSONRPC: "2.0", ID: callID, Result: CallToolResult{Content: []*ContentBlock{{Type: "text", Text: "stdio-finished"}}}})
			}
		}
		os.Exit(0)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	client, err := NewClient(t.Context(), &ServerConfig{Name: "stdio-elicitation", Transport: "stdio", Command: executable, Args: []string{"-test.run=^TestStdioElicitationSubprocess$"}, Env: map[string]string{"GOKIN_TEST_MCP_ELICITATION": "1"}, Timeout: 200 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	client.SetElicitationHandler(func(ctx context.Context, _ string, _ *ElicitationRequest) (*ElicitationResult, error) {
		select {
		case <-time.After(450 * time.Millisecond):
			return &ElicitationResult{Action: "accept", Content: map[string]any{"name": "Ada"}}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	// Race-enabled child startup is outside this phase's short call budget.
	client.config.Timeout = 5 * time.Second
	if err := client.Initialize(t.Context()); err != nil {
		t.Fatal(err)
	}
	client.config.Timeout = 200 * time.Millisecond
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	result, err := client.CallTool(ctx, "operation", nil)
	if err != nil || len(result.Content) != 1 || result.Content[0].Text != "stdio-finished" {
		t.Fatalf("stdio result: %+v, %v", result, err)
	}
}

func TestLegacySSENestedElicitation(t *testing.T) {
	stream := make(chan *JSONRPCMessage, 8)
	callIDs := make(chan any, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "event: endpoint\ndata: /messages\n\n")
			w.(http.Flusher).Flush()
			for {
				select {
				case message := <-stream:
					data, _ := json.Marshal(message)
					fmt.Fprintf(w, "data: %s\n\n", data)
					w.(http.Flusher).Flush()
				case <-r.Context().Done():
					return
				}
			}
		}
		var message JSONRPCMessage
		if json.NewDecoder(r.Body).Decode(&message) != nil {
			w.WriteHeader(400)
			return
		}
		switch {
		case message.Method == MethodInitialize:
			stream <- &JSONRPCMessage{JSONRPC: "2.0", ID: message.ID, Result: InitializeResult{ProtocolVersion: "2025-11-25", ServerInfo: &ServerInfo{Name: "sse-fixture", Version: "1"}}}
		case message.Method == MethodToolsCall:
			callIDs <- message.ID
			stream <- &JSONRPCMessage{JSONRPC: "2.0", ID: "sse-question", Method: "elicitation/create", Params: simpleElicitationParams()}
		case message.IsResponse():
			result, _ := message.Result.(map[string]any)
			if result["action"] != "accept" {
				t.Error("legacy elicitation was not accepted")
			}
			stream <- &JSONRPCMessage{JSONRPC: "2.0", ID: <-callIDs, Result: CallToolResult{Content: []*ContentBlock{{Type: "text", Text: "sse-finished"}}}}
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(server.Close)
	client, err := NewClient(t.Context(), &ServerConfig{Name: "legacy-elicitation", Transport: "sse", URL: server.URL, Timeout: 200 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	client.SetElicitationHandler(func(ctx context.Context, _ string, _ *ElicitationRequest) (*ElicitationResult, error) {
		select {
		case <-time.After(450 * time.Millisecond):
			return &ElicitationResult{Action: "accept", Content: map[string]any{"name": "Ada"}}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := client.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	result, err := client.CallTool(ctx, "operation", nil)
	if err != nil || len(result.Content) != 1 || result.Content[0].Text != "sse-finished" {
		t.Fatalf("legacy result: %+v, %v", result, err)
	}
}

func readClientSend(t *testing.T, tr *fakeTransport) *JSONRPCMessage {
	t.Helper()
	select {
	case message := <-tr.sent:
		return message
	case <-time.After(2 * time.Second):
		t.Fatal("client did not send a response")
		return nil
	}
}

func elicitationClient(t *testing.T) (*Client, *fakeTransport) {
	t.Helper()
	tr := newFakeTransport()
	client := newClientWithTransport(t.Context(), &ServerConfig{Name: "fixture", Timeout: 150 * time.Millisecond}, tr)
	client.mu.Lock()
	client.initialized = true
	client.mu.Unlock()
	t.Cleanup(func() { _ = client.Close() })
	return client, tr
}

func simpleElicitationParams() map[string]any {
	return map[string]any{"message": "Display name?", "requestedSchema": map[string]any{"type": "object", "properties": map[string]any{"name": map[string]any{"type": "string"}}, "required": []any{"name"}}}
}

func TestServerRequestsPreserveIDsAndDoNotBlockReceive(t *testing.T) {
	client, tr := elicitationClient(t)
	for _, id := range []any{"server-1", json.Number("9007199254740993"), float64(0), json.Number("-7")} {
		tr.feed(&JSONRPCMessage{ID: id, Method: MethodPing})
		reply := readClientSend(t, tr)
		if fmt.Sprint(reply.ID) != fmt.Sprint(id) || reply.Error != nil || reply.Result == nil {
			t.Fatalf("ID/result changed: %+v", reply)
		}
	}
	tr.feed(&JSONRPCMessage{ID: "unsupported", Method: "sampling/createMessage"})
	if reply := readClientSend(t, tr); reply.Error == nil || reply.Error.Code != ErrCodeMethodNotFound {
		t.Fatalf("unsupported method was not answered: %+v", reply)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	client.SetElicitationHandler(func(ctx context.Context, _ string, _ *ElicitationRequest) (*ElicitationResult, error) {
		close(entered)
		select {
		case <-release:
			return &ElicitationResult{Action: "accept", Content: map[string]any{"name": "Ada"}}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	done := make(chan error, 1)
	go func() { _, err := client.CallTool(t.Context(), "operation", nil); done <- err }()
	call := readClientSend(t, tr)
	// Same ID in both directions must not consume the client call's response.
	tr.feed(&JSONRPCMessage{ID: call.ID, Method: "elicitation/create", Params: simpleElicitationParams()})
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("handler not entered")
	}
	tr.feed(&JSONRPCMessage{ID: "parallel-ping", Method: MethodPing})
	if reply := readClientSend(t, tr); reply.ID != "parallel-ping" {
		t.Fatal("user input blocked the receive pump")
	}
	// Human time must not consume the 150 ms MCP processing budget.
	time.Sleep(350 * time.Millisecond)
	close(release)
	reply := readClientSend(t, tr)
	result, ok := reply.Result.(*ElicitationResult)
	if !ok || result.Action != "accept" || result.Content["name"] != "Ada" {
		t.Fatalf("unexpected elicitation result: %+v", reply)
	}
	tr.feed(&JSONRPCMessage{ID: call.ID, Result: map[string]any{"content": []any{}}})
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestElicitationRequiresAnInteractiveOperation(t *testing.T) {
	for _, kind := range []string{"unsolicited", "health-check", "headless", "delegated"} {
		t.Run(kind, func(t *testing.T) {
			client, tr := elicitationClient(t)
			client.SetElicitationHandler(func(context.Context, string, *ElicitationRequest) (*ElicitationResult, error) {
				t.Error("server borrowed a terminal outside an interactive operation")
				return &ElicitationResult{Action: "cancel"}, nil
			})
			var call *JSONRPCMessage
			done := make(chan error, 1)
			if kind != "unsolicited" {
				ctx := t.Context()
				method := MethodPing
				if kind == "headless" || kind == "delegated" {
					if kind == "headless" {
						ctx, _ = tools.ContextWithHeadlessPermissions(ctx, false, "default")
					} else {
						ctx = hooks.ContextWithRuntimeInfo(ctx, hooks.RuntimeInfo{AgentID: "delegated-worker"})
					}
					method = MethodToolsCall
				}
				go func() { _, err := client.request(ctx, method, nil); done <- err }()
				call = readClientSend(t, tr)
			}
			tr.feed(&JSONRPCMessage{ID: "human", Method: "elicitation/create", Params: simpleElicitationParams()})
			if reply := readClientSend(t, tr); reply.Error == nil || reply.Error.Code != ErrCodeInvalidParams {
				t.Fatalf("unavailable interaction not answered: %+v", reply)
			}
			if call != nil {
				tr.feed(&JSONRPCMessage{ID: call.ID, Result: map[string]any{}})
				if err := <-done; err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestRPCIDsRemainExactAndBounded(t *testing.T) {
	for _, value := range []any{json.Number("1e999999999"), json.Number("1e-999999999"), json.Number("1.5"), nil, true} {
		if _, ok := rpcIDKey(value); ok {
			t.Fatalf("invalid or unbounded ID accepted: %v", value)
		}
	}
	if !sameJSONRPCID(json.Number("1.0"), int64(1)) || sameJSONRPCID("1", 1) || sameJSONRPCID(json.Number("9007199254740993"), json.Number("9007199254740992")) {
		t.Fatal("numeric RPC identity was rounded or confused with string identity")
	}
}

type delayedReplyTransport struct {
	*fakeTransport
	release chan struct{}
}

func (tr *delayedReplyTransport) SendContext(ctx context.Context, message *JSONRPCMessage) error {
	if err := tr.fakeTransport.Send(message); err != nil {
		return err
	}
	if message.IsResponse() {
		select {
		case <-tr.release:
		case <-tr.done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func TestServerCanReuseIDBeforeResponseSendReturns(t *testing.T) {
	tr := &delayedReplyTransport{fakeTransport: newFakeTransport(), release: make(chan struct{})}
	client := newClientWithTransport(t.Context(), &ServerConfig{Name: "reuse"}, tr)
	t.Cleanup(func() { _ = client.Close() })
	t.Cleanup(func() { close(tr.release) })
	for range 2 {
		tr.feed(&JSONRPCMessage{ID: "reused", Method: MethodPing})
		if reply := readClientSend(t, tr.fakeTransport); reply.ID != "reused" || reply.Error != nil {
			t.Fatalf("valid reused ID was refused: %+v", reply)
		}
	}
	if client.ctx.Err() != nil {
		t.Fatal("client disconnected because a delivered response had not returned from Send")
	}
}

func TestDuplicateActiveServerRequestStopsPendingInput(t *testing.T) {
	client, tr := elicitationClient(t)
	entered, stopped := make(chan struct{}), make(chan struct{})
	client.SetElicitationHandler(func(ctx context.Context, _ string, _ *ElicitationRequest) (*ElicitationResult, error) {
		close(entered)
		<-ctx.Done()
		close(stopped)
		return nil, ctx.Err()
	})
	done := make(chan error, 1)
	go func() { _, err := client.CallTool(t.Context(), "operation", nil); done <- err }()
	_ = readClientSend(t, tr)
	tr.feed(&JSONRPCMessage{ID: "duplicate", Method: "elicitation/create", Params: simpleElicitationParams()})
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("handler did not start")
	}
	tr.feed(&JSONRPCMessage{ID: "duplicate", Method: MethodPing})
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("protocol violation left pending UI running")
	}
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("call survived a terminated session: %v", err)
	}
}

func TestElicitationPanicAndInvalidResultAreAnswered(t *testing.T) {
	for _, kind := range []string{"panic", "invalid-result"} {
		t.Run(kind, func(t *testing.T) {
			client, tr := elicitationClient(t)
			client.SetElicitationHandler(func(context.Context, string, *ElicitationRequest) (*ElicitationResult, error) {
				if kind == "panic" {
					panic("private handler internals")
				}
				return &ElicitationResult{Action: "accept", Content: map[string]any{"unrequested": "private-value"}}, nil
			})
			done := make(chan error, 1)
			go func() { _, err := client.CallTool(t.Context(), "operation", nil); done <- err }()
			call := readClientSend(t, tr)
			tr.feed(&JSONRPCMessage{ID: "question", Method: "elicitation/create", Params: simpleElicitationParams()})
			reply := readClientSend(t, tr)
			if reply.Error == nil || strings.Contains(reply.Error.Message, "private") || reply.Result != nil {
				t.Fatalf("failed handler leaked input or left the server waiting: %+v", reply)
			}
			tr.feed(&JSONRPCMessage{ID: call.ID, Result: map[string]any{"content": []any{}}})
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestElicitationDoesNotSendAfterAuthorityRevocation(t *testing.T) {
	tr := newFakeTransport()
	var revoked atomic.Bool
	cfg := &ServerConfig{Name: "guarded", Timeout: 150 * time.Millisecond, guard: func(context.Context) error {
		if revoked.Load() {
			return errors.New("authority revoked")
		}
		return nil
	}}
	client := newClientWithTransport(t.Context(), cfg, tr)
	t.Cleanup(func() { _ = client.Close() })
	client.mu.Lock()
	client.initialized = true
	client.mu.Unlock()
	client.SetElicitationHandler(func(context.Context, string, *ElicitationRequest) (*ElicitationResult, error) {
		revoked.Store(true)
		return &ElicitationResult{Action: "accept", Content: map[string]any{"name": "private-value"}}, nil
	})
	done := make(chan error, 1)
	go func() { _, err := client.CallTool(t.Context(), "operation", nil); done <- err }()
	_ = readClientSend(t, tr)
	tr.feed(&JSONRPCMessage{ID: "question", Method: "elicitation/create", Params: simpleElicitationParams()})
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("request timeout did not resume after authority revocation")
	}
	select {
	case message := <-tr.sent:
		t.Fatalf("revoked authority still received a response: %+v", message)
	default:
	}
}

func TestElicitationCancellationAndShutdown(t *testing.T) {
	for _, mode := range []string{"server", "caller", "deadline", "shutdown"} {
		t.Run(mode, func(t *testing.T) {
			client, tr := elicitationClient(t)
			ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
			defer cancel()
			entered, stopped := make(chan struct{}), make(chan struct{})
			client.SetElicitationHandler(func(ctx context.Context, _ string, _ *ElicitationRequest) (*ElicitationResult, error) {
				close(entered)
				<-ctx.Done()
				close(stopped)
				// A late UI callback cannot turn cancellation into acceptance.
				return &ElicitationResult{Action: "accept", Content: map[string]any{"name": "late"}}, nil
			})
			done := make(chan error, 1)
			go func() { _, err := client.CallTool(ctx, "operation", nil); done <- err }()
			call := readClientSend(t, tr)
			tr.feed(&JSONRPCMessage{ID: "question", Method: "elicitation/create", Params: simpleElicitationParams()})
			select {
			case <-entered:
			case <-ctx.Done():
				t.Fatal("handler not started")
			}
			switch mode {
			case "server":
				tr.feed(&JSONRPCMessage{Method: "notifications/cancelled", Params: map[string]any{"requestId": "question"}})
			case "caller":
				cancel()
			case "shutdown":
				_ = client.Close()
			}
			select {
			case <-stopped:
			case <-time.After(2 * time.Second):
				t.Fatal("input did not stop")
			}
			if mode == "server" {
				reply := readClientSend(t, tr)
				if result, ok := reply.Result.(*ElicitationResult); !ok || result.Action != "cancel" || result.Content != nil {
					t.Fatalf("late input was sent: %+v", reply)
				}
				tr.feed(&JSONRPCMessage{ID: call.ID, Result: map[string]any{"content": []any{}}})
			} else if mode != "shutdown" {
				found := false
				for !found {
					reply := readClientSend(t, tr)
					if result, ok := reply.Result.(*ElicitationResult); ok && result.Action == "accept" {
						t.Fatal("cancelled input was accepted")
					}
					found = reply.Method == "notifications/cancelled"
				}
			}
			if err := <-done; mode == "deadline" && !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("caller deadline lost: %v", err)
			}
		})
	}
}

func TestURLRequiredErrorNeverReplaysToolAndFiltersCompletion(t *testing.T) {
	client, tr := elicitationClient(t)
	client.SetElicitationHandler(func(context.Context, string, *ElicitationRequest) (*ElicitationResult, error) {
		return &ElicitationResult{Action: "accept"}, nil
	})
	done := make(chan error, 1)
	go func() { _, err := client.CallTool(t.Context(), "mutating-operation", nil); done <- err }()
	call := readClientSend(t, tr)
	tr.feed(&JSONRPCMessage{ID: call.ID, Error: &Error{Code: -32042, Message: "External interaction required", Data: map[string]any{"elicitations": []any{map[string]any{"mode": "url", "message": "Connect", "url": "https://example.com/connect", "elicitationId": "known-id"}}}}})
	if err := <-done; err == nil || !strings.Contains(err.Error(), "explicitly retry") {
		t.Fatalf("missing manual-retry outcome: %v", err)
	}
	select {
	case message := <-tr.sent:
		t.Fatalf("tool was replayed: %+v", message)
	default:
	}
	if client.completeURLElicitation(map[string]any{"elicitationId": "unknown"}) {
		t.Fatal("unsolicited completion accepted")
	}
	if !client.completeURLElicitation(map[string]any{"elicitationId": "known-id"}) || client.completeURLElicitation(map[string]any{"elicitationId": "known-id"}) {
		t.Fatal("completion was not delivered exactly once")
	}
}

func TestURLRequiredHandlerPanicDoesNotEscapeOrReplay(t *testing.T) {
	client, tr := elicitationClient(t)
	client.SetElicitationHandler(func(context.Context, string, *ElicitationRequest) (*ElicitationResult, error) {
		panic("private handler details")
	})
	done := make(chan error, 1)
	go func() { _, err := client.CallTool(t.Context(), "operation", nil); done <- err }()
	call := readClientSend(t, tr)
	tr.feed(&JSONRPCMessage{ID: call.ID, Error: &Error{Code: -32042, Data: map[string]any{"elicitations": []any{map[string]any{"mode": "url", "message": "Connect", "url": "https://example.com/connect", "elicitationId": "known-id"}}}}})
	if err := <-done; err == nil || strings.Contains(err.Error(), "private") {
		t.Fatalf("handler panic escaped or leaked: %v", err)
	}
	select {
	case message := <-tr.sent:
		t.Fatalf("failed interaction replayed the call: %+v", message)
	default:
	}
}

func TestURLCompletionNotificationsReachManagerOnlyForAcceptedFlows(t *testing.T) {
	client, tr := elicitationClient(t)
	manager := NewManager(nil)
	receipts := make(chan string, 4)
	manager.SetElicitationCompletedCallback(func(server string) { receipts <- server })
	manager.wireClientNotifications("fixture", client)
	client.trackURLElicitation("known", client.generation.Load())
	for _, id := range []string{"unknown", "known", "known"} {
		tr.feed(&JSONRPCMessage{Method: "notifications/elicitation/complete", Params: map[string]any{"elicitationId": id}})
	}
	select {
	case server := <-receipts:
		if server != "fixture" {
			t.Fatal("notification lost server identity")
		}
	case <-time.After(time.Second):
		t.Fatal("accepted flow's completion was not delivered")
	}
	tr.feed(&JSONRPCMessage{ID: "receipt-barrier", Method: MethodPing})
	_ = readClientSend(t, tr)
	select {
	case <-receipts:
		t.Fatal("unknown or repeated completion reached the application")
	default:
	}
	previous := client.generation.Load()
	client.cancelServerRequests()
	client.trackURLElicitation("stale", previous)
	if client.completeURLElicitation(map[string]any{"elicitationId": "stale"}) {
		t.Fatal("a stale interaction was retained after connection invalidation")
	}
}

func TestHTTPNestedElicitationPausesTimeoutAndIgnoresReplyBody(t *testing.T) {
	replies := make(chan *JSONRPCMessage, 1)
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.WriteHeader(405)
			return
		}
		var message JSONRPCMessage
		if err := json.NewDecoder(r.Body).Decode(&message); err != nil {
			http.Error(w, "bad request", 400)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case message.Method == MethodInitialize:
			params := message.Params.(map[string]any)
			if _, ok := params["capabilities"].(map[string]any)["elicitation"]; !ok {
				t.Error("elicitation capability not advertised")
			}
			_ = json.NewEncoder(w).Encode(&JSONRPCMessage{JSONRPC: "2.0", ID: message.ID, Result: map[string]any{"protocolVersion": "2025-11-25", "serverInfo": map[string]any{"name": "fixture", "version": "1"}}})
		case message.Method == MethodToolsCall:
			calls.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			request, _ := json.Marshal(&JSONRPCMessage{JSONRPC: "2.0", ID: message.ID, Method: "elicitation/create", Params: simpleElicitationParams()})
			fmt.Fprintf(w, "data: %s\n\n", request)
			w.(http.Flusher).Flush()
			select {
			case reply := <-replies:
				result, _ := reply.Result.(map[string]any)
				if result["action"] != "accept" {
					t.Error("missing user acceptance")
				}
				response, _ := json.Marshal(&JSONRPCMessage{JSONRPC: "2.0", ID: message.ID, Result: map[string]any{"content": []any{map[string]any{"type": "text", "text": "finished"}}}})
				fmt.Fprintf(w, "data: %s\n\n", response)
			case <-r.Context().Done():
			}
		case message.IsResponse():
			// Deliberately collide with the pending tool ID. This HTTP body
			// acknowledges a client reply; it must never finish the tool.
			_ = json.NewEncoder(w).Encode(&JSONRPCMessage{JSONRPC: "2.0", ID: message.ID, Result: map[string]any{"content": []any{map[string]any{"type": "text", "text": "incorrect-ack-result"}}}})
			replies <- &message
		default:
			w.WriteHeader(http.StatusAccepted)
		}
	}))
	t.Cleanup(server.Close)
	client, err := NewClient(t.Context(), &ServerConfig{Name: "nested-http", Transport: "http", URL: server.URL, Timeout: 200 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	client.SetElicitationHandler(func(ctx context.Context, server string, request *ElicitationRequest) (*ElicitationResult, error) {
		select {
		case <-time.After(450 * time.Millisecond):
			return &ElicitationResult{Action: "accept", Content: map[string]any{"name": "Ada"}}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := client.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	result, err := client.CallTool(ctx, "operation", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Content) != 1 || result.Content[0].Text != "finished" || calls.Load() != 1 {
		t.Fatalf("tool result or execution count changed: %+v, calls %d", result, calls.Load())
	}
}
