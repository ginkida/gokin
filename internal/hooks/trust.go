package hooks

import "gokin/internal/config"

// IsWorkspaceTrusted reports whether workDir exactly matches a persisted trust
// entry. Trust is stored outside the project in the user's main config; a
// repository cannot authorize its own executable hooks.
func IsWorkspaceTrusted(workDir string, trusted []string) bool {
	return config.IsWorkspaceTrusted(workDir, trusted)
}
