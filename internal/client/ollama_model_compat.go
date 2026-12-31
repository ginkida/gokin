package client

import "strings"

// Local Ollama models keep their inference metadata even when their hosted
// providers have been removed. These profiles do not register hosted clients.
func ollamaCompatibilityProfile(baseName string) (ModelProfile, bool) {
	switch {
	case strings.HasPrefix(baseName, "minimax"):
		return ModelProfile{Family: "minimax", ContextWindow: 204800, SupportsTools: true, IsCoding: true}, true
	default:
		return ModelProfile{}, false
	}
}
