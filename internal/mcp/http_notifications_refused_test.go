package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// The GET notification stream is optional. A server that refuses it with a
// client error other than 405 must not be polled for the life of the
// connection.
func TestHTTPNotificationStreamStopsOnClientErrorRefusal(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusUnauthorized, http.StatusNotFound, http.StatusMethodNotAllowed} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var gets atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					gets.Add(1)
					w.WriteHeader(status)
					return
				}
				var msg JSONRPCMessage
				_ = json.NewDecoder(r.Body).Decode(&msg)
				w.WriteHeader(http.StatusAccepted)
			}))
			defer server.Close()

			transport, err := NewHTTPTransport(context.Background(), server.URL, nil, 5*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer transport.Close()
			if err := transport.SendContext(context.Background(), &JSONRPCMessage{JSONRPC: "2.0", Method: "notifications/initialized"}); err != nil {
				t.Fatal(err)
			}
			transport.mu.Lock()
			done := transport.notificationsDone
			transport.mu.Unlock()
			if done == nil {
				t.Fatal("notification stream was not started")
			}
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Fatalf("stream kept retrying after HTTP %d (%d requests)", status, gets.Load())
			}
			if got := gets.Load(); got != 1 {
				t.Fatalf("expected one GET, got %d", got)
			}
		})
	}
}
