package config

import "strings"

const (
	KimiBaseURL      = "https://api.kimi.ai/coding"
	DefaultKimiModel = "k3.2-flash"
	KimiProModel     = "k3.1-pro"
)

// KimiK3 also recognizes the developer platform's kimi-k3 IDs when the
// operator has selected a custom Messages endpoint.
func KimiK3(model string) bool {
	m := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(model)), "kimi-")
	return m == "k3" || strings.HasPrefix(m, "k3.") || strings.HasPrefix(m, "k3-") || strings.HasPrefix(m, "k3:")
}

func KimiSupportsThinking(model string) bool {
	m := strings.ToLower(strings.TrimSpace(model))
	return KimiK3(m) || strings.HasPrefix(m, "kimi-for-coding") || strings.HasPrefix(m, "kimi-k2")
}

// KimiModelAlias keeps small and large model selections on the same API.
// Kimi Code and the developer platform use different model IDs.
func KimiModelAlias(current, selection string) string {
	var model string
	switch strings.ToLower(strings.TrimSpace(selection)) {
	case "flash", "fast", "haiku":
		model = DefaultKimiModel
	case "pro", "strong", "sonnet", "opus":
		model = KimiProModel
	default:
		if KimiK3(selection) || strings.HasPrefix(strings.ToLower(selection), "kimi-for-coding") {
			return strings.ToLower(strings.TrimSpace(selection))
		}
		return selection
	}
	if strings.HasPrefix(strings.ToLower(current), "kimi-k") {
		return "kimi-" + model
	}
	return model
}
