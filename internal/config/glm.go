package config

import (
	"strings"
)

const (
	GLMFlagshipModel = "glm-5.3"
	GLMFlashModel    = "glm-5.3-flash"
	DefaultGLMModel  = GLMFlashModel
)

// GLMAlwaysOnReasoning includes 5.4, the 5.3 Flash variants and tagged gateway IDs.
// Older GLM models still support disabling reasoning.
func GLMAlwaysOnReasoning(model string) bool {
	m := strings.ToLower(strings.TrimSpace(model))
	for _, base := range []string{"glm-5.4", GLMFlagshipModel} {
		if m == base || strings.HasPrefix(m, base+"-") || strings.HasPrefix(m, base+"[") || strings.HasPrefix(m, base+":") {
			return true
		}
	}
	return false
}
