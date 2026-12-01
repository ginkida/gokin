package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func receiveHTTPWithin(t *testing.T, transport *HTTPTransport) *JSONRPCMessage {
	t.Helper()
	type outcome struct {
		message *JSONRPCMessage
		err     error
	}
	done := make(chan outcome, 1)
	go func() {
		msg, err := transport.Receive()
		done <- outcome{msg, err}
	}()
	select {
	case result := <-done:
		if result.err != nil {
			t.Fatal(result.err)
		}
		return result.message
	case <-time.After(3 * time.Second):
		transport.Close()
		t.Fatal("stream did not deliver a message")
		return nil
	}
}

func TestHTTPClientInitializesBeforeSSEConnectionCloses(t *testing.T) {
	notification := make(chan struct{}, 1)
	allowResponse := make(chan struct{})
	release := make(chan struct{})
	var allowOnce sync.Once
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var request JSONRPCMessage
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			http.Error(w, "invalid request", 400)
			return
		}
		if request.Method == MethodInitialized {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Mcp-Session-Id", "stream-session")
		io.WriteString(w, "\ufeffid: prime\r\ndata:\r\n\r\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/message\"}\r\n\r\n")
		w.(http.Flusher).Flush()
		select {
		case <-allowResponse:
		case <-r.Context().Done():
			return
		}
		fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"id\":%v,\"result\":{\"protocolVersion\":\"%s\",\"serverInfo\":{\"name\":\"streaming-fixture\",\"version\":\"1\"}}}\n\n", request.ID, ProtocolVersion)
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(release); allowOnce.Do(func() { close(allowResponse) }) })
	client, err := NewClient(t.Context(), &ServerConfig{Name: "stream", Transport: "http", URL: server.URL, Timeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { client.Close() })
	client.SetNotificationHandler(func(method string, _ any) {
		if method == "notifications/message" {
			notification <- struct{}{}
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- client.Initialize(ctx) }()
	select {
	case <-notification:
		allowOnce.Do(func() { close(allowResponse) })
	case <-ctx.Done():
		t.Fatal("notification was buffered until the response/EOF")
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("initialize waited for the server to close its SSE stream")
	}
}

func TestHTTPNotificationStreamResumesWithSessionAndProtocol(t *testing.T) {
	var gets atomic.Int32
	headers := make(chan http.Header, 3)
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			var request JSONRPCMessage
			json.NewDecoder(r.Body).Decode(&request)
			if request.Method == MethodInitialized {
				w.WriteHeader(http.StatusAccepted)
				return
			}
			w.Header().Set("Mcp-Session-Id", "notification-session")
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%v,"result":{}}`, request.ID)
			return
		}
		headers <- r.Header.Clone()
		count := gets.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		if count == 1 {
			io.WriteString(w, "id: first-event\nretry: 100\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/first\"}\n\n")
			return // Simulate a stream disconnect; the next GET must resume it.
		}
		w.(http.Flusher).Flush()
		// The established GET must outlive the POST timeout and caller context.
		select {
		case <-time.After(250 * time.Millisecond):
		case <-r.Context().Done():
			return
		}
		io.WriteString(w, "id: second-event\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/second\"}\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(release) })
	transport, err := NewHTTPTransport(t.Context(), server.URL, map[string]string{"Authorization": "Bearer fixture"}, 100*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { transport.Close() })
	if err := transport.Send(&JSONRPCMessage{ID: 1, Method: MethodInitialize}); err != nil {
		t.Fatal(err)
	}
	receiveHTTPWithin(t, transport)
	transport.SetProtocolVersion(ProtocolVersion)
	ctx, cancel := context.WithCancel(t.Context())
	if err := transport.SendContext(ctx, &JSONRPCMessage{Method: MethodInitialized}); err != nil {
		cancel()
		t.Fatal(err)
	}
	cancel()
	if msg := receiveHTTPWithin(t, transport); msg.Method != "notifications/first" {
		t.Fatalf("first notification = %+v", msg)
	}
	if msg := receiveHTTPWithin(t, transport); msg.Method != "notifications/second" {
		t.Fatalf("resumed notification = %+v", msg)
	}
	first, second := <-headers, <-headers
	for _, h := range []http.Header{first, second} {
		if h.Get("Mcp-Session-Id") != "notification-session" || h.Get("Mcp-Protocol-Version") != ProtocolVersion || h.Get("Authorization") != "Bearer fixture" {
			t.Fatalf("notification stream lost connection headers: %v", h)
		}
	}
	if second.Get("Last-Event-ID") != "first-event" {
		t.Fatalf("notification stream did not resume from the delivered cursor: %v", second)
	}
	if err := transport.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestHTTPPOSTStreamCancellationAndPrematureEOF(t *testing.T) {
	for _, mode := range []string{"cancel", "eof"} {
		t.Run(mode, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				w.Header().Set("Mcp-Session-Id", "unconfirmed")
				if mode == "cancel" {
					io.WriteString(w, "id: primer\ndata:\n\n")
				} else {
					io.WriteString(w, "data:\n\n")
				}
				w.(http.Flusher).Flush()
				if mode == "cancel" {
					<-r.Context().Done()
				}
			}))
			defer server.Close()
			transport, err := NewHTTPTransport(t.Context(), server.URL, nil, 5*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer transport.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
			defer cancel()
			err = transport.SendContext(ctx, &JSONRPCMessage{ID: "request-id", Method: MethodInitialize})
			if mode == "cancel" && !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("SSE cancellation = %v", err)
			}
			if mode == "eof" && !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatalf("missing response = %v", err)
			}
			if transport.sessionID != "" {
				t.Fatal("unfinished initialize established a session")
			}
		})
	}
}

func TestHTTPPOSTResumptionNeverReplaysMutatingRequest(t *testing.T) {
	var posts, gets atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		if r.Method == http.MethodPost {
			posts.Add(1)
			w.Header().Set("Mcp-Session-Id", "pending-session")
			io.WriteString(w, "id: accepted\nretry: 100\ndata:\n\n")
			return
		}
		if r.Header.Get("Mcp-Session-Id") != "pending-session" {
			t.Error("SSE resume lost the pending session")
		}
		switch gets.Add(1) {
		case 1:
			if r.Header.Get("Last-Event-ID") != "accepted" {
				t.Error("first resume cursor lost")
			}
			io.WriteString(w, "id: progress\nretry: 100\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\"}\n\n")
		case 2:
			if r.Header.Get("Last-Event-ID") != "progress" {
				t.Error("second resume cursor lost")
			}
			io.WriteString(w, "id: result\ndata: {\"jsonrpc\":\"2.0\",\"id\":7,\"result\":{\"done\":true}}\n\n")
		default:
			t.Error("unexpected extra SSE resume")
		}
	}))
	defer server.Close()
	transport, err := NewHTTPTransport(t.Context(), server.URL, nil, 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer transport.Close()
	if err := transport.Send(&JSONRPCMessage{ID: 7, Method: MethodToolsCall, Params: map[string]any{"name": "mutate"}}); err != nil {
		t.Fatal(err)
	}
	if msg := receiveHTTPWithin(t, transport); msg.Method != "notifications/progress" {
		t.Fatalf("missing streamed progress: %+v", msg)
	}
	if msg := receiveHTTPWithin(t, transport); !sameJSONRPCID(msg.ID, 7) || msg.Result == nil {
		t.Fatalf("missing resumed result: %+v", msg)
	}
	if posts.Load() != 1 || gets.Load() != 2 || transport.sessionID != "pending-session" {
		t.Fatalf("unsafe request replay or lost session: POST=%d GET=%d session=%q", posts.Load(), gets.Load(), transport.sessionID)
	}
}

func TestHTTPPOSTResumeHonorsDeadlineBeforeRetry(t *testing.T) {
	var gets atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			gets.Add(1)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "id: accepted\nretry: 5000\ndata:\n\n")
	}))
	defer server.Close()
	transport, err := NewHTTPTransport(t.Context(), server.URL, nil, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer transport.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	err = transport.SendContext(ctx, &JSONRPCMessage{ID: 1, Method: MethodToolsCall})
	if !errors.Is(err, context.DeadlineExceeded) || gets.Load() != 0 {
		t.Fatalf("retry ignored deadline: error=%v GET=%d", err, gets.Load())
	}
}

func TestSSEDecoderHandlesWireFramingAndBounds(t *testing.T) {
	decoder := newSSEDecoder(strings.NewReader("\ufeffid: first\rretry: 125\rdata: one\rdata:  two\r\rid: ignored\x00id\nretry: -1\ndata\n\n"))
	first, err := decoder.Next()
	if err != nil || string(first.Data) != "one\n two" || first.ID != "first" || first.Retry != 125*time.Millisecond {
		t.Fatalf("SSE framing: %+v %v", first, err)
	}
	second, err := decoder.Next()
	if err != nil || second.HasID || second.HasRetry || len(second.Data) != 0 {
		t.Fatalf("invalid SSE control values were applied: %+v %v", second, err)
	}
	decoder = newSSEDecoder(strings.NewReader("data: " + strings.Repeat("x", int(maxHTTPResponseBodyBytes))))
	if _, err := decoder.Next(); err == nil {
		t.Fatal("unbounded SSE event accepted")
	}
	decoder = newSSEDecoder(strings.NewReader("id: incomplete\ndata: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{}}\n"))
	if _, err := decoder.Next(); !errors.Is(err, io.EOF) {
		t.Fatalf("unterminated SSE event was committed: %v", err)
	}
}

func TestHTTPInitializeNegotiatesProtocolBeforeNotification(t *testing.T) {
	for _, version := range []string{"2024-11-05", ProtocolVersion, "2099-01-01", ""} {
		t.Run(version, func(t *testing.T) {
			var initialized atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					w.WriteHeader(http.StatusMethodNotAllowed)
					return
				}
				var request JSONRPCMessage
				json.NewDecoder(r.Body).Decode(&request)
				if request.Method == MethodInitialized {
					if r.Header.Get("Mcp-Protocol-Version") != version {
						t.Errorf("negotiated protocol header = %q, want %q", r.Header.Get("Mcp-Protocol-Version"), version)
					}
					initialized.Add(1)
					w.WriteHeader(http.StatusAccepted)
					return
				}
				json.NewEncoder(w).Encode(JSONRPCMessage{JSONRPC: "2.0", ID: request.ID, Result: InitializeResult{
					ProtocolVersion: version, ServerInfo: &ServerInfo{Name: "fixture", Version: "1"},
				}})
			}))
			defer server.Close()
			client, err := NewClient(t.Context(), &ServerConfig{Name: "protocol", Transport: "http", URL: server.URL, Timeout: time.Second})
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			err = client.Initialize(t.Context())
			valid := version == "2024-11-05" || version == ProtocolVersion
			if valid != (err == nil) || valid != (initialized.Load() == 1) {
				t.Fatalf("protocol %q: initialized=%d error=%v", version, initialized.Load(), err)
			}
		})
	}
}
