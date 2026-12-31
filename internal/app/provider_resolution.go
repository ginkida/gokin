package app

import (
	"strings"

	"gokin/internal/config"
)

// runtimeProviderForConfig returns the provider that should drive runtime
// behavior such as prompt addenda, routing heuristics, and retry policy.
func runtimeProviderForConfig(cfg *config.Config) string {
	if cfg == nil {
		return ""
	}
	return cfg.ModelProvider()
}

func normalizeProvider(provider string) string {
	return strings.ToLower(strings.TrimSpace(provider))
}
