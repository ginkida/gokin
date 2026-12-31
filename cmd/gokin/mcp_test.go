package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"gokin/internal/config"
	"gokin/internal/mcp"
	"gokin/internal/mcpauth"
	"gopkg.in/yaml.v3"
)

type consentWriter struct {
	bytes.Buffer
	onURL func(string) error
	err   error
}

func (w *consentWriter) Write(data []byte) (int, error) {
	n, err := w.Buffer.Write(data)
	if w.onURL != nil {
		for _, line := range strings.Split(string(data), "\n") {
			if strings.Contains(line, "/authorize?") {
				w.err = w.onURL(line)
			}
		}
	}
	return n, err
}

func TestMCPCLIConsentPersistsOnlyPublicSettingsAndLogsOut(t *testing.T) {
	var base string
	var challenge string
	var grants, revocations, browsers atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/mcp":
			w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+base+`/meta"`)
			w.WriteHeader(401)
		case "/meta":
			json.NewEncoder(w).Encode(map[string]any{"resource": base + "/mcp", "authorization_servers": []string{base}, "scopes_supported": []string{"read", "write"}})
		case "/.well-known/oauth-authorization-server":
			json.NewEncoder(w).Encode(map[string]any{"issuer": base, "authorization_endpoint": base + "/authorize", "token_endpoint": base + "/token", "revocation_endpoint": base + "/revoke", "code_challenge_methods_supported": []string{"S256"}, "scopes_supported": []string{"read", "write", "offline_access"}})
		case "/token":
			grants.Add(1)
			r.ParseForm()
			sum := sha256.Sum256([]byte(r.Form.Get("code_verifier")))
			if base64.RawURLEncoding.EncodeToString(sum[:]) != challenge || r.Form.Get("resource") != base+"/mcp" || r.Form.Get("client_id") != "public-client" {
				t.Error("CLI token request lost PKCE, client identity or audience")
			}
			fmt.Fprint(w, `{"access_token":"private-cli-access","refresh_token":"private-cli-refresh","token_type":"Bearer","expires_in":3600}`)
		case "/revoke":
			revocations.Add(1)
			w.WriteHeader(200)
		default:
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	base = server.URL
	cfg := config.DefaultConfig()
	saves := 0
	store := mcpauth.FileStore{Root: t.TempDir()}
	options := mcpCLIOptions{
		load:  func() (*config.Config, error) { return cfg, nil },
		save:  func(*config.Config) error { saves++; return nil },
		store: store, browser: func(string) error { browsers.Add(1); return nil },
	}
	output := &consentWriter{onURL: func(address string) error {
		u, err := url.Parse(address)
		if err != nil {
			return err
		}
		query := u.Query()
		challenge = query.Get("code_challenge")
		if query.Get("scope") != "offline_access" {
			t.Errorf("explicitly empty scopes were not preserved: %q", query.Get("scope"))
		}
		callback := query.Get("redirect_uri") + "?" + url.Values{"state": {query.Get("state")}, "code": {"private-cli-code"}}.Encode()
		response, err := http.Get(callback)
		if err != nil {
			return err
		}
		response.Body.Close()
		if response.StatusCode != 200 {
			return fmt.Errorf("callback returned %d", response.StatusCode)
		}
		return nil
	}}
	run := func(args ...string) {
		t.Helper()
		command := newMCPCmdWithOptions(options)
		command.SetOut(output)
		command.SetErr(output)
		command.SetIn(strings.NewReader(""))
		command.SetArgs(args)
		if err := command.ExecuteContext(t.Context()); err != nil {
			t.Fatal(err)
		}
		if output.err != nil {
			t.Fatal(output.err)
		}
	}
	run("add", "test", "--transport", "http", base+"/mcp")
	run("login", "test", "--no-browser", "--client-id", "public-client", "--oauth-scopes", "")
	if grants.Load() != 1 || browsers.Load() != 0 || saves != 2 {
		t.Fatalf("unexpected login effects: grants=%d browser=%d saves=%d", grants.Load(), browsers.Load(), saves)
	}
	run("auth-status", "test")
	if !strings.Contains(output.String(), "signed in") {
		t.Fatal("missing authenticated status")
	}
	serialized, err := yaml.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"private-cli-access", "private-cli-refresh", "private-cli-code"} {
		if strings.Contains(output.String(), secret) || strings.Contains(string(serialized), secret) {
			t.Fatal("OAuth credential leaked to output or config")
		}
	}
	if cfg.MCP.Servers[0].OAuth.Scopes == nil || *cfg.MCP.Servers[0].OAuth.Scopes != "" {
		t.Fatal("public empty scopes lost after login")
	}
	run("logout", "test")
	if revocations.Load() != 2 {
		t.Fatal("logout did not revoke both tokens")
	}
	run("auth-status", "test")
	if !strings.Contains(output.String(), "signed out") {
		t.Fatal("logout retained authentication")
	}
}

func TestMCPCLIRejectsUnpersistedPluginOAuthOverrides(t *testing.T) {
	cfg := config.DefaultConfig()
	command := newMCPCmdWithOptions(mcpCLIOptions{
		load: func() (*config.Config, error) { return cfg, nil },
		plugins: func(*config.Config) ([]*mcp.ServerConfig, error) {
			return []*mcp.ServerConfig{{Name: "plugin:test:api", Transport: "http", URL: "https://example.com/mcp"}}, nil
		},
	})
	command.SetArgs([]string{"login", "plugin:test:api", "--client-id", "override"})
	command.SetOut(&bytes.Buffer{})
	command.SetErr(&bytes.Buffer{})
	if err := command.ExecuteContext(t.Context()); err == nil || !strings.Contains(err.Error(), "owning plugin") {
		t.Fatalf("plugin override was silently ignored: %v", err)
	}
}

func TestMCPAddKeepsProviderModelPair(t *testing.T) {
	previous := cfgFile
	t.Cleanup(func() { cfgFile = previous })
	t.Chdir(t.TempDir())
	t.Setenv("GOKIN_MODEL", "")
	t.Setenv("GOKIN_BACKEND", "")
	cfgFile = filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(cfgFile, []byte("api: {active_provider: deepseek, deepseek_key: fixture}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := newMCPCmd()
	cmd.SetArgs([]string{"add", "demo", "--", "true"})
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadFrom(cfgFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := config.NormalizeConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.ModelProvider() != "deepseek" || config.DetectKnownProviderFromModel(cfg.Model.Name) != "deepseek" || len(cfg.MCP.Servers) != 1 {
		t.Fatalf("saved %s with model %s, servers %+v", cfg.ModelProvider(), cfg.Model.Name, cfg.MCP.Servers)
	}
}
