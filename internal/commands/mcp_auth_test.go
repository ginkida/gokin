package commands

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"gokin/internal/mcp"
)

func TestMCPAddRetainsAuthRequiredServerForLogin(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(401)
		fmt.Fprint(w, "private-error-body")
	}))
	defer server.Close()
	app := newFakeApp(t, nil)
	defer app.mgr.Shutdown(context.Background())
	defer withStubbedSave(t, app)()
	text, err := (&MCPCommand{}).Execute(t.Context(), []string{"add", "needs-auth", "http", server.URL}, app)
	if err != nil || !strings.Contains(text, "/mcp login needs-auth") {
		t.Fatalf("auth-required add failed: %s %v", text, err)
	}
	if _, exists := app.mgr.GetServerConfig("needs-auth"); !exists || len(app.cfg.MCP.Servers) != 1 || app.saveHits != 1 {
		t.Fatal("auth-required server was rolled back instead of saved")
	}
	if len(app.registry.List()) != 0 {
		t.Fatal("unauthenticated tools registered")
	}
}

func TestMCPLoginRequiresPresentationAndRejectsCallbackArgs(t *testing.T) {
	app := newFakeApp(t, []*mcp.ServerConfig{{Name: "api", Transport: "http", URL: "https://example.com/mcp"}})
	defer app.mgr.Shutdown(context.Background())
	_, err := (&MCPCommand{}).Execute(t.Context(), []string{"login", "api", "--no-browser"}, app)
	if err == nil || !strings.Contains(err.Error(), "gokin mcp login") {
		t.Fatalf("headless consent started without a presentation surface: %v", err)
	}
	text, err := (&MCPCommand{}).Execute(t.Context(), []string{"login", "api", "http://localhost:8765/callback?code=secret"}, app)
	if err != nil || !strings.Contains(text, "Usage:") || strings.Contains(text, "code=") {
		t.Fatal("callback URL accepted as a command argument")
	}
}
