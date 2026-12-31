package config

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestKimiSelectionSurvivesNormalizationAndSave(t *testing.T) {
	t.Setenv("GOKIN_BACKEND", "")
	t.Setenv("GOKIN_MODEL", "")
	t.Setenv("GOKIN_KIMI_KEY", "env-kimi-key")
	t.Setenv("KIMI_API_KEY", "secondary-env-key")
	for _, tc := range []struct{ name, raw, want string }{
		{"active", "api: {active_provider: kimi}", DefaultKimiModel},
		{"backend", "api: {backend: kimi}", DefaultKimiModel},
		{"provider", "model: {provider: kimi}", DefaultKimiModel},
		{"preset", "model: {preset: kimi}", DefaultKimiModel},
		{"model", "model: {name: K3.1-PRO}", KimiProModel},
		{"subscription", "api: {active_provider: kimi}\nmodel: {provider: kimi, name: k3.1-pro-highspeed}", "k3.1-pro-highspeed"},
		{"legacy", "api: {kimi_key: stored-kimi-key, minimax_key: discard-me, retry: {providers: {kimi: {http_timeout: 55s}}}}\nmodel: {provider: kimi, name: kimi-for-coding, fallback_providers: [glm, minimax, deepseek], custom_base_url: 'https://api.kimi.com/coding'}", "kimi-for-coding"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte(tc.raw), 0600); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadFrom(path)
			if err != nil {
				t.Fatal(err)
			}
			MigrateConfig(cfg)
			if err := NormalizeConfig(cfg); err != nil {
				t.Fatal(err)
			}
			if cfg.API.GetActiveProvider() != "kimi" || cfg.API.Backend != "kimi" || cfg.Model.Provider != "kimi" || cfg.Model.Name != tc.want || cfg.API.GetActiveKey() != "env-kimi-key" {
				t.Fatalf("selection=%s/%s backend=%s", cfg.Model.Provider, cfg.Model.Name, cfg.API.Backend)
			}
			if tc.name == "legacy" && (cfg.API.Retry.Providers["kimi"].HTTPTimeout != 55*time.Second || !slices.Equal(cfg.Model.FallbackProviders, []string{"glm", "deepseek"}) || cfg.Model.CustomBaseURL != "https://api.kimi.com/coding") {
				t.Fatal("legacy Kimi settings lost")
			}
			if err := cfg.Clone().Save(); err != nil {
				t.Fatal(err)
			}
			stored, err := os.ReadFile(path)
			if err != nil || bytes.Contains(stored, []byte("env-kimi-key")) || bytes.Contains(stored, []byte("discard-me")) || tc.name == "legacy" && !bytes.Contains(stored, []byte("stored-kimi-key")) {
				t.Fatal("credential provenance or legacy cleanup failed")
			}
		})
	}
}

func TestKimiOverridesDoNotReuseAnotherProvidersEndpoint(t *testing.T) {
	t.Setenv("GOKIN_BACKEND", "")
	t.Setenv("GOKIN_MODEL", "k3.1-pro")
	cfg := DefaultConfig()
	cfg.Model.Preset = "glm"
	cfg.Model.CustomBaseURL = "https://old.invalid"
	loadFromEnv(cfg)
	if err := NormalizeConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Model.Name != KimiProModel || cfg.Model.Provider != "kimi" || cfg.Model.CustomBaseURL != "" {
		t.Fatalf("env selection=%+v", cfg.Model)
	}
	cfg.Model.CustomBaseURL = "https://api.kimi.com/coding"
	cfg.SelectProvider(GetProvider("kimi"))
	if cfg.Model.CustomBaseURL == "" {
		t.Fatal("same-provider change erased Kimi gateway")
	}
	cfg.SelectProvider(GetProvider("deepseek"))
	if cfg.Model.CustomBaseURL != "" {
		t.Fatal("Kimi gateway leaked to DeepSeek")
	}
}

func TestKimiAuthDoesNotAcceptOtherProviderKeys(t *testing.T) {
	cfg := DefaultConfig()
	cfg.SelectProvider(GetProvider("kimi"))
	cfg.API.APIKey, cfg.API.GLMKey, cfg.API.DeepSeekKey = "generic-key", "glm-only", "deepseek-only"
	if err := cfg.Validate(); err != ErrMissingAuth {
		t.Fatalf("wrong credentials counted as Kimi authentication: %v", err)
	}
	cfg.API.KimiKey = "kimi-test-key"
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestKimiRolesAndLocalTags(t *testing.T) {
	for selection, want := range map[string]string{"haiku": DefaultKimiModel, "flash": DefaultKimiModel, "fast": DefaultKimiModel, "pro": KimiProModel, "strong": KimiProModel, "sonnet": KimiProModel, "opus": KimiProModel} {
		t.Run(selection, func(t *testing.T) {
			for _, key := range []string{"GOKIN_SMALL_FAST_MODEL", "ANTHROPIC_DEFAULT_HAIKU_MODEL", "ANTHROPIC_SMALL_FAST_MODEL"} {
				t.Setenv(key, "")
			}
			actual, err := ResolveModelAlias("kimi", "k3.1-pro", selection)
			if err != nil || actual != want {
				t.Fatalf("got %q, %v", actual, err)
			}
		})
	}
	if AlwaysOnReasoning("ollama", "k3.1-pro") || SupportsReasoningEffort("ollama", "k3.2-flash") {
		t.Fatal("Ollama inherited hosted Kimi request policy")
	}
	if api := (&APIConfig{APIKey: "legacy", ActiveProvider: "kimi"}); api.GetActiveKey() != "" || api.HasProvider("kimi") {
		t.Fatal("legacy credential should not authenticate Kimi")
	}
}
