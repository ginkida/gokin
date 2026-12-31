package config

import (
	"fmt"
	"strings"

	"gokin/internal/logging"
)

// MigrateConfig migrates old configuration format to new format.
func MigrateConfig(cfg *Config) {
	migrateRemovedProviders(cfg)
	migrated := false

	// Apply preset if specified
	if cfg.Model.Preset != "" {
		if cfg.Model.ApplyPreset(cfg.Model.Preset) {
			migrated = true
		}
	}

	if cfg.Model.Provider == "" || cfg.Model.Provider == "auto" {
		cfg.Model.Provider = cfg.ModelProvider()
		migrated = true
	}

	// Normalize backend to match provider
	if cfg.API.Backend == "auto" && cfg.Model.Provider != "" {
		cfg.API.Backend = cfg.Model.Provider
	}

	if migrated {
		// MUST NOT print to stdout: MigrateConfig runs inside client.NewClient
		// on EVERY ApplyConfig (and at boot), and a raw write corrupts the
		// Bubble Tea alt-screen TUI. Log it instead.
		logging.Info("configuration migrated to new format")
	}
}

// DetectProvider determines the provider from model name.
func DetectProvider(modelName string) string {
	return DetectProviderFromModel(modelName)
}

// ModelProvider resolves partial configurations before client construction.
// An explicit local backend owns its model names, including Kimi tags.
func (c *Config) ModelProvider() string {
	if preset, ok := ModelPresets[c.Model.Preset]; ok {
		return preset.Provider
	}
	if provider := strings.ToLower(strings.TrimSpace(c.Model.Provider)); provider != "" && provider != "auto" {
		return provider
	}
	active := strings.ToLower(strings.TrimSpace(c.API.GetActiveProvider()))
	if active != "ollama" && c.Model.Name != DefaultGLMModel {
		if detected := DetectKnownProviderFromModel(c.Model.Name); detected != "" {
			return detected
		}
	}
	if active != "" && active != "auto" {
		return active
	}
	return "glm"
}

// SelectName applies an explicit model override in place of a saved preset.
func (m *ModelConfig) SelectName(name string) {
	m.Name, m.Preset, m.nameExplicit = name, "", true
}

// SelectProvider installs an explicit choice without carrying a previous
// provider's endpoint or allowing a saved preset to undo the selection.
func (c *Config) SelectProvider(p *ProviderDef) {
	if c.ModelProvider() != p.Name {
		c.Model.CustomBaseURL = ""
	}
	c.ActivateProvider(p)
	c.Model.Name, c.Model.Preset, c.Model.nameExplicit = p.DefaultModel, "", false
}

// ActivateProvider points every section at p and keeps the selected model. An
// unlabelled api_key stays with the provider it was saved for.
func (c *Config) ActivateProvider(p *ProviderDef) {
	if owner := c.LegacyKeyOwner(); owner != p.Name {
		c.API.bindLegacyKey(owner)
	}
	c.API.releaseProjectKey()
	c.API.ActiveProvider, c.API.Backend, c.Model.Provider = p.Name, p.Name, p.Name
}

// LegacyKeyOwner names the provider an unlabelled api_key was saved for. An
// explicit api section wins over a model section that points elsewhere.
func (c *Config) LegacyKeyOwner() string {
	if active := strings.ToLower(strings.TrimSpace(c.API.ActiveProvider)); active != "" && active != "auto" {
		return active
	}
	// GLM is also the built-in backend, so only another value is a choice.
	if backend := strings.ToLower(strings.TrimSpace(c.API.Backend)); backend != "glm" && GetProvider(backend) != nil {
		return backend
	}
	return c.ModelProvider()
}

// NormalizeConfig ensures configuration is consistent and valid.
func NormalizeConfig(cfg *Config) error {
	migrateRemovedProviders(cfg)
	if err := ValidateKeybindings(cfg.UI.Keybindings); err != nil {
		return err
	}
	if err := ValidateReasoningEffort(cfg.Model.ReasoningEffort); err != nil {
		return err
	}
	cfg.Model.ReasoningEffort = strings.ToLower(strings.TrimSpace(cfg.Model.ReasoningEffort))
	if err := ValidateRetryConfig(cfg); err != nil {
		return err
	}

	owner := cfg.LegacyKeyOwner()
	cfg.Model.Provider = cfg.ModelProvider()
	// Switching the active provider must not hand it another provider's key.
	if owner != cfg.Model.Provider {
		cfg.API.bindLegacyKey(owner)
	}
	cfg.API.Backend, cfg.API.ActiveProvider = cfg.Model.Provider, cfg.Model.Provider
	// DefaultConfig supplies GLM Flash even when YAML only selects a provider.
	// Preserve explicit token limits and never send that inherited ID elsewhere.
	if p := GetProvider(cfg.Model.Provider); p != nil && (cfg.Model.Name == "" || !cfg.Model.nameExplicit && cfg.Model.Name == DefaultGLMModel) {
		cfg.Model.Name = p.DefaultModel
	}

	// Validate that we have an API key for the active provider
	// Keys are loaded from environment or config when client is created
	// So we don't validate here - let the client creation handle missing keys

	// Apply preset if specified
	if cfg.Model.Preset != "" {
		if !cfg.Model.ApplyPreset(cfg.Model.Preset) {
			return fmt.Errorf("unknown preset: %s (available: %s)",
				cfg.Model.Preset,
				strings.Join(ListPresets(), ", "))
		}
	} else if matchProvider := providerDefaultPreset(cfg.Model.Provider); matchProvider != "" &&
		!cfg.Model.nameExplicit && looksLikeDefaultModelConfig(&cfg.Model) {
		// Provider was set explicitly (e.g. "glm") but Name/MaxOutputTokens
		// are still the zero-preset defaults (glm-5 / glm-5.1 / glm-5.2 /
		// 131072 — see looksLikeDefaultModelConfig in
		// presets.go). The user almost certainly wanted the provider's
		// preset — apply it so output isn't truncated just because they
		// skipped the preset.
		_ = cfg.Model.ApplyPreset(matchProvider)
	}

	resolvedModel, err := ResolveModelAlias(cfg.Model.Provider, cfg.Model.Name, cfg.Model.Name)
	if err != nil {
		return err
	}
	cfg.Model.Name = resolvedModel

	// Normalize retry provider keys for case-insensitive lookups.
	if len(cfg.API.Retry.Providers) > 0 {
		normalized := make(map[string]ProviderRetryConfig, len(cfg.API.Retry.Providers))
		for provider, override := range cfg.API.Retry.Providers {
			key := strings.ToLower(strings.TrimSpace(provider))
			if key == "" {
				continue
			}
			normalized[key] = override
		}
		cfg.API.Retry.Providers = normalized
	}

	// Fallback health labels and factory routing must refer to real providers.
	// A typo previously fell into generic model auto-detection and silently
	// created another GLM client under a bogus provider name.
	if len(cfg.Model.FallbackProviders) > 0 {
		normalized := make([]string, 0, len(cfg.Model.FallbackProviders))
		seen := make(map[string]struct{}, len(cfg.Model.FallbackProviders))
		for _, provider := range cfg.Model.FallbackProviders {
			provider = strings.ToLower(strings.TrimSpace(provider))
			if provider == "" {
				continue
			}
			if GetProvider(provider) == nil {
				return fmt.Errorf("unknown fallback provider %q", provider)
			}
			if _, exists := seen[provider]; exists {
				continue
			}
			seen[provider] = struct{}{}
			normalized = append(normalized, provider)
		}
		cfg.Model.FallbackProviders = normalized
	}

	return nil
}

// GetEffectiveAPIKey returns the effective API key for the active provider.
func (c *Config) GetEffectiveAPIKey() (string, error) {
	key := c.API.GetActiveKey()
	if key != "" {
		return key, nil
	}
	return "", fmt.Errorf("API key not configured for provider: %s", c.API.GetActiveProvider())
}
