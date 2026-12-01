package config

import (
	"testing"

	"gokin/internal/mcpauth"
	"gopkg.in/yaml.v3"
)

func TestOAuthConfigRoundTripAndSnapshotIsolation(t *testing.T) {
	var cfg Config
	if err := yaml.Unmarshal([]byte("mcp:\n  servers:\n    - name: api\n      transport: http\n      url: https://example.com/mcp\n      oauth:\n        client_id: public\n        scopes: ''\n        callback_port: 8765\n"), &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.MCP.Servers[0].OAuth.Scopes == nil {
		t.Fatal("explicit empty scope was lost")
	}
	cfg.SetSnapshotRevision(1)
	clone := cfg.Clone()
	*clone.MCP.Servers[0].OAuth.Scopes = "broad"
	clone.MCP.Servers[0].OAuth.ClientID = "changed"
	snapshot, _ := cfg.SnapshotMCP()
	*snapshot.Servers[0].OAuth.Scopes = "snapshot-mutated"
	if *cfg.MCP.Servers[0].OAuth.Scopes != "" || cfg.MCP.Servers[0].OAuth.ClientID != "public" {
		t.Fatal("mutable OAuth settings leaked across configuration snapshots")
	}
	data, err := yaml.Marshal(cfg.MCP)
	if err != nil {
		t.Fatal(err)
	}
	var decoded MCPConfig
	if err := yaml.Unmarshal(data, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.Servers[0].OAuth.Scopes == nil || *decoded.Servers[0].OAuth.Scopes != "" {
		t.Fatal("explicit empty scope did not round trip")
	}
	if (mcpauth.Config{}).Scopes != nil {
		t.Fatal("unset scopes should remain distinct")
	}
}
