package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestReconnectRetriesRejectedHandshakeOnLiveTransport(t *testing.T) {
	t.Setenv("MCP_PROTOCOL_NEGOTIATION", "legacy")
	var handshakes atomic.Int32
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
		case MethodInitialize:
			if handshakes.Add(1) == 2 {
				_ = json.NewEncoder(w).Encode(&JSONRPCMessage{JSONRPC: "2.0", ID: request.ID, Error: &Error{Code: -32603, Message: "fixture rejection"}})
				return
			}
			writeRPCResult(w, &request, InitializeResult{ProtocolVersion: ProtocolVersion, ServerInfo: &ServerInfo{Name: "reconnect"}})
		case MethodInitialized:
			w.WriteHeader(http.StatusAccepted)
		case MethodPing:
			writeRPCResult(w, &request, map[string]any{})
		default:
			t.Errorf("unexpected MCP method %q", request.Method)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	client, err := NewClient(ctx, &ServerConfig{Name: "reconnect", Transport: "http", URL: server.URL, Timeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if err := client.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	client.mu.RLock()
	original := client.transport
	client.mu.RUnlock()
	if err := original.Close(); err != nil {
		t.Fatal(err)
	}
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for handshakes.Load() < 3 || !client.IsInitialized() {
		select {
		case <-ticker.C:
		case <-ctx.Done():
			t.Fatalf("client did not recover after %d handshake attempts", handshakes.Load())
		}
	}
	if err := client.Ping(ctx); err != nil {
		t.Fatalf("reconnected client cannot ping: %v", err)
	}
}

func TestDirectInitializeHandlesNotificationBeforeResponse(t *testing.T) {
	transport := newFakeTransport()
	server := startFakeServer(t, transport, nil)
	defer server.cancel()
	defer transport.Close()
	server.SetHandleHook(func(method string) {
		if method == MethodInitialize {
			transport.feed(&JSONRPCMessage{JSONRPC: "2.0", Method: "notifications/message"})
		}
	})
	seen := make(chan string, 1)
	// Direct initialization runs inside receiveLoop, so use a client without a
	// second receiver, exactly as the reconnect path does.
	client := &Client{
		transport: transport, config: &ServerConfig{Name: "reconnect", Timeout: time.Second},
		ctx: t.Context(), notificationHandler: func(method string, _ any) { seen <- method },
	}
	if err := client.initializeDirect(); err != nil {
		t.Fatal(err)
	}
	if !client.IsInitialized() {
		t.Fatal("reconnect did not publish initialized state")
	}
	select {
	case method := <-seen:
		if method != "notifications/message" {
			t.Fatal(method)
		}
	case <-time.After(time.Second):
		t.Fatal("reconnect dropped the preceding notification")
	}
	client.notifWg.Wait()
}

func TestDirectInitializeBoundsUnresponsiveServer(t *testing.T) {
	transport := newFakeTransport()
	defer transport.Close()
	client := &Client{transport: transport, config: &ServerConfig{Name: "stalled", Timeout: 100 * time.Millisecond}, ctx: t.Context()}
	start := time.Now()
	if err := client.initializeDirect(); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("reconnect timeout = %v", err)
	}
	if time.Since(start) > time.Second {
		t.Fatal("reconnect exceeded its handshake bound")
	}
	if client.IsInitialized() {
		t.Fatal("failed reconnect published initialized state")
	}
}
