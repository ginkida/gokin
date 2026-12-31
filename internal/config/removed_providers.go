package config

import (
	"log/slog"
	"os"
	"strings"

	"gopkg.in/yaml.v3"
)

// RemovedProviderKeys accepts old saved credentials only for migration. These
// keys are discarded and never used to authenticate a supported provider.
type RemovedProviderKeys struct {
	MiniMaxKey string `yaml:"minimax_key,omitempty"`
}

// UnmarshalYAML retains the historical tool-budget setting while giving the
// provider-neutral spelling precedence when both keys are present.
func (c *ToolsConfig) UnmarshalYAML(node *yaml.Node) error {
	type plain ToolsConfig
	if err := node.Decode((*plain)(c)); err != nil {
		return err
	}
	var legacy struct {
		Budget  *int      `yaml:"kimi_tool_budget"`
		Current yaml.Node `yaml:"tool_budget"`
	}
	if err := node.Decode(&legacy); err != nil {
		return err
	}
	if legacy.Current.Kind == 0 && legacy.Budget != nil {
		c.ToolBudget = *legacy.Budget
	}
	return nil
}

func removedProvider(value string) bool {
	return strings.EqualFold(strings.TrimSpace(value), "minimax")
}

func removedModel(value, provider string) bool {
	// Ollama model names are local identifiers, including names of hosted models.
	if strings.EqualFold(strings.TrimSpace(provider), "ollama") {
		return false
	}
	value = strings.ToLower(strings.TrimSpace(value))
	return strings.HasPrefix(value, "minimax")
}

// savedProvider is the provider that raw saved settings select: the first of
// model.provider, api.active_provider and api.backend which names one.
func savedProvider(names ...string) string {
	for _, name := range names {
		if name = strings.TrimSpace(name); name != "" && !strings.EqualFold(name, "auto") {
			return name
		}
	}
	return ""
}

func migrateRemovedProviders(cfg *Config) {
	if cfg == nil {
		return
	}
	migratePrimary := removedProvider(cfg.API.ActiveProvider) || removedProvider(cfg.API.Backend) ||
		removedProvider(cfg.Model.Provider) || removedProvider(cfg.Model.Preset) || removedModel(cfg.Model.Name, cfg.ModelProvider())
	removed := migratePrimary || cfg.API.MiniMaxKey != ""
	cfg.API.MiniMaxKey = ""
	fallbacks := make([]string, 0, len(cfg.Model.FallbackProviders))
	for _, provider := range cfg.Model.FallbackProviders {
		if removedProvider(provider) {
			removed = true
			continue
		}
		fallbacks = append(fallbacks, provider)
	}
	for provider := range cfg.API.Retry.Providers {
		if removedProvider(provider) {
			delete(cfg.API.Retry.Providers, provider)
			removed = true
		}
	}
	if !removed {
		return
	}
	cfg.Model.FallbackProviders = fallbacks
	message := "MiniMax was removed. Discarded obsolete MiniMax settings."
	if migratePrimary {
		cfg.API.ActiveProvider, cfg.API.Backend = "glm", "glm"
		// A saved generic key or custom gateway may belong to the removed provider.
		cfg.API.APIKey, cfg.API.LegacyKeyProvider = "", ""
		cfg.Model.CustomBaseURL = ""
		cfg.Model.Preset = ""
		cfg.Model.ApplyPreset("glm")
		message = "MiniMax was removed. Migrated to GLM with its default model. Configure a GLM key with /login glm if needed."
	}
	if cfg.removedProviderWarned {
		return
	}
	cfg.removedProviderWarned = true
	slog.Warn(message)
}

// migrateLegacyKimiModel keeps configs last saved before Kimi was removed and
// restored usable. It runs once keys are loaded, on saved choices only: an ID
// requested for this run still reports its own error, and gateways keep theirs.
func migrateLegacyKimiModel(cfg *Config) {
	if cfg == nil || cfg.Model.Preset != "" || strings.TrimSpace(os.Getenv("GOKIN_MODEL")) != "" || cfg.ModelProvider() != "kimi" {
		return
	}
	switch strings.ToLower(strings.TrimRight(strings.TrimSpace(cfg.Model.CustomBaseURL), "/")) {
	case "", KimiBaseURL, "https://api.kimi.com/coding":
	default:
		return
	}
	name := strings.ToLower(strings.TrimSpace(cfg.Model.Name))
	platform := strings.HasPrefix(name, "kimi") || strings.HasPrefix(name, "moonshot")
	chosen := false
	for _, provider := range []string{cfg.API.ActiveProvider, cfg.API.Backend, cfg.Model.Provider} {
		chosen = chosen || strings.EqualFold(strings.TrimSpace(provider), "kimi")
	}
	// An unlabelled api_key next to a Kimi model is not evidence of a GLM key.
	hasGLM := cfg.API.GLMKey != "" || cfg.API.LegacyKeyFor("glm") != "" &&
		(cfg.API.LegacyKeyProvider == "glm" || cfg.LegacyKeyOwner() == "glm")
	switch {
	case (platform || name == "k3" || strings.HasPrefix(name, "k3-")) && !chosen && cfg.API.KimiKey == "" && hasGLM:
		slog.Warn("No Kimi Code key found for the saved model. Using GLM with its default model. Run /login kimi to use Kimi.", "model", cfg.Model.Name)
		cfg.SelectProvider(GetProvider("glm"))
		cfg.Model.ApplyPreset("glm")
	case platform && !strings.HasPrefix(name, "kimi-for-coding"):
		slog.Warn("Kimi Code does not serve the saved model. Using its default model.", "model", cfg.Model.Name, "replacement", DefaultKimiModel)
		cfg.Model.Name = DefaultKimiModel
	}
}

// DiscardRemovedProviderSettings prevents an explicit wizard selection from
// being migrated back to GLM when the saved YAML is loaded again. Other settings
// remain in the raw tree so setup preserves unknown and unrelated fields.
func DiscardRemovedProviderSettings(api, model map[string]any) {
	value := func(section map[string]any, key string) string { s, _ := section[key].(string); return s }
	removed := removedProvider(value(api, "active_provider")) || removedProvider(value(api, "backend")) ||
		removedProvider(value(model, "provider")) || removedProvider(value(model, "preset")) ||
		removedModel(value(model, "name"), savedProvider(value(model, "provider"), value(api, "active_provider"), value(api, "backend")))
	if fallbacks, ok := model["fallback_providers"].([]any); ok {
		retained := make([]any, 0, len(fallbacks))
		for _, fallback := range fallbacks {
			provider, _ := fallback.(string)
			if !removedProvider(provider) {
				retained = append(retained, fallback)
			}
		}
		model["fallback_providers"] = retained
	}
	if retry, ok := api["retry"].(map[string]any); ok {
		if providers, ok := retry["providers"].(map[string]any); ok {
			for provider := range providers {
				if removedProvider(provider) {
					delete(providers, provider)
				}
			}
		}
	}
	delete(api, "minimax_key")
	if removed {
		delete(api, "api_key")
		delete(api, "legacy_key_provider")
		delete(model, "custom_base_url")
		delete(model, "preset")
	}
}
