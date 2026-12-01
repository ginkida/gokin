package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gokin/internal/mcpauth"
)

func TestManagerUsesSavedOAuthAndRefreshesBeforeCalls(t *testing.T) {
	var calls, refreshes, gets atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			refreshes.Add(1)
			r.ParseForm()
			if r.Form.Get("refresh_token") != "rotating-refresh" || !strings.HasSuffix(r.Form.Get("resource"), "/mcp") {
				t.Error("refresh token or audience lost")
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"access_token":"fresh-access","refresh_token":"new-refresh","token_type":"Bearer","expires_in":3600}`)
			return
		}
		if r.Header.Get("Authorization") != "Bearer fresh-access" {
			w.WriteHeader(401)
			return
		}
		if r.Method == http.MethodGet {
			gets.Add(1)
			w.WriteHeader(405)
			return
		}
		var request JSONRPCMessage
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		if request.ID == nil {
			w.WriteHeader(202)
			return
		}
		var result any = map[string]any{}
		switch request.Method {
		case MethodInitialize:
			result = InitializeResult{ProtocolVersion: ProtocolVersion, ServerInfo: &ServerInfo{Name: "oauth-fixture", Version: "1"}}
		case MethodToolsList:
			result = ListToolsResult{Tools: []*ToolInfo{{Name: "echo", InputSchema: &JSONSchema{Type: "object"}}}}
		case MethodToolsCall:
			calls.Add(1)
			result = CallToolResult{Content: []*ContentBlock{{Type: "text", Text: "authenticated answer"}}}
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(JSONRPCMessage{JSONRPC: "2.0", ID: request.ID, Result: result})
	}))
	defer server.Close()
	store := mcpauth.FileStore{Root: t.TempDir()}
	cfg := &ServerConfig{Name: "oauth", Transport: "http", URL: server.URL + "/mcp", Timeout: time.Second, oauthStore: store}
	auth, err := cfg.OAuthClient(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Save(auth.Account(), mcpauth.Credential{Resource: auth.Resource, TokenEndpoint: server.URL + "/token", ClientID: "registered", AuthMethod: "none", AccessToken: "expired-access", RefreshToken: "rotating-refresh", Expiry: time.Now().Add(-time.Minute)}); err != nil {
		t.Fatal(err)
	}
	manager := NewManager([]*ServerConfig{cfg})
	defer manager.Shutdown(context.Background())
	if err := manager.Connect(t.Context(), cfg.Name); err != nil {
		t.Fatal(err)
	}
	client, _ := manager.GetClient(cfg.Name)
	result, err := client.CallTool(t.Context(), "echo", nil)
	if err != nil || len(result.Content) != 1 || result.Content[0].Text != "authenticated answer" {
		t.Fatalf("authenticated call failed: %v", err)
	}
	deadline := time.After(time.Second)
	for gets.Load() == 0 {
		select {
		case <-deadline:
			t.Fatal("notification GET was not authenticated")
		case <-time.After(time.Millisecond):
		}
	}
	if calls.Load() != 1 || refreshes.Load() != 1 {
		t.Fatalf("unexpected replay: calls=%d refreshes=%d", calls.Load(), refreshes.Load())
	}
	if err := auth.Logout(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := client.CallTool(t.Context(), "echo", nil); !errors.Is(err, mcpauth.ErrLoginRequired) {
		t.Fatalf("signed-out client kept sending tokens: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatal("tool executed after logout")
	}
}

func TestOAuthStaticAuthorizationPrecedenceAndNo401Replay(t *testing.T) {
	for _, transport := range []string{"http", "sse"} {
		t.Run(transport, func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				if r.Header.Get("Authorization") != "Bearer explicit" {
					t.Error("configured Authorization header was replaced")
				}
				w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="https://example.com/private?token=do-not-print"`)
				w.WriteHeader(401)
				fmt.Fprint(w, "secret-error-body")
			}))
			defer server.Close()
			client, err := NewClient(t.Context(), &ServerConfig{Name: "static", Transport: transport, URL: server.URL, Timeout: time.Second, Headers: map[string]string{"Authorization": "Bearer explicit"}, OAuth: &mcpauth.Config{}})
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			err = client.Initialize(t.Context())
			var authErr *AuthRequiredError
			if !errors.As(err, &authErr) || requests.Load() != 1 {
				t.Fatalf("401 was replayed or not typed: %v requests=%d", err, requests.Load())
			}
			if strings.Contains(err.Error(), "secret-error") || strings.Contains(err.Error(), "do-not-print") {
				t.Fatal("credential-bearing diagnostics leaked")
			}
		})
	}
}
