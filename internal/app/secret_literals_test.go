package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gokin/internal/config"
	"gokin/internal/security"
)

func TestConfigSecretsCoverLegacyKeyBehindEnvironmentKey(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	for _, p := range config.Providers {
		for _, env := range p.EnvVars {
			t.Setenv(env, "")
		}
	}
	for _, key := range []string{"GOKIN_API_KEY", "GOKIN_MODEL", "GOKIN_BACKEND"} {
		t.Setenv(key, "")
	}
	const saved, env = "opaquesavedlegacykey0987654321zz", "opaqueglmenvironmentkey1234567890"
	t.Setenv("GOKIN_GLM_KEY", env)
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("api: {active_provider: deepseek, api_key: "+saved+"}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadFrom(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		security.UnregisterSecretLiteral(saved)
		security.UnregisterSecretLiteral(env)
	})
	registerConfigSecrets(cfg)
	if cfg.API.GetActiveKey() != saved {
		t.Fatal("fixture no longer sends the saved key")
	}
	if out := security.NewSecretRedactor().Redact("value " + saved + " " + env); strings.Contains(out, saved) || strings.Contains(out, env) {
		t.Fatalf("credential in use was not redacted: %s", out)
	}
}
