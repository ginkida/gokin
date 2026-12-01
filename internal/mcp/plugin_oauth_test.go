package mcp

import (
	"context"
	"testing"

	"gokin/internal/mcpauth"
)

func TestPluginOAuthPublicSettingsAndRevocation(t *testing.T) {
	manifest := `{"name":"suite","userConfig":{"client":{"type":"string","default":"public-client"}},"mcpServers":{"api":{"type":"http","url":"https://example.com/mcp","oauth":{"clientId":"${user_config.client}","callbackPort":8765,"scopes":"","authServerMetadataUrl":"https://example.com/oauth/meta"}}}}`
	authority, plugin, _, work := pluginMCPFixture(t, manifest)
	configs, err := LoadClaudePluginServers(authority, work)
	if err != nil || len(configs) != 1 {
		t.Fatalf("plugin OAuth settings rejected: %v", err)
	}
	cfg := configs[0]
	if cfg.OAuth.ClientID != "public-client" || cfg.OAuth.CallbackPort != 8765 || cfg.OAuth.Scopes == nil || *cfg.OAuth.Scopes != "" || cfg.OAuth.AuthServerMetadataURL != "https://example.com/oauth/meta" {
		t.Fatalf("public OAuth settings lost: %+v", cfg.OAuth)
	}
	cfg.oauthStore = mcpauth.FileStore{Root: t.TempDir()}
	auth, err := cfg.OAuthClient(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.oauthStore.Save(auth.Account(), mcpauth.Credential{Resource: auth.Resource, ClientID: "public-client", AccessToken: "fixture-token"}); err != nil {
		t.Fatal(err)
	}
	if _, err := auth.AccessToken(t.Context()); err != nil {
		t.Fatal(err)
	}
	// Changing even public settings invalidates the in-flight plugin authority.
	writePluginMCPFile(t, plugin, ".claude-plugin/plugin.json", `{"name":"suite","mcpServers":{"api":{"type":"http","url":"https://example.com/mcp","oauth":{"clientId":"changed"}}}}`)
	if _, err := auth.AccessToken(context.Background()); err == nil {
		t.Fatal("changed plugin retained access to old OAuth authority")
	}
}

func TestPluginOAuthRejectsSecretFieldsAndInvalidSettings(t *testing.T) {
	for _, definition := range []string{
		`{"type":"http","url":"https://example.com/mcp","oauth":{"clientSecret":"do-not-store"}}`,
		`{"type":"http","url":"https://example.com/mcp","oauth":{"callbackPort":70000}}`,
		`{"type":"http","url":"https://example.com/mcp","oauth":{"authServerMetadataUrl":"http://remote.example/meta"}}`,
		`{"command":"node","oauth":{}}`,
	} {
		authority, _, _, work := pluginMCPFixture(t, `{"name":"suite","mcpServers":{"api":`+definition+`}}`)
		if _, err := LoadClaudePluginServers(authority, work); err == nil {
			t.Fatal("invalid OAuth definition accepted")
		}
	}
}
