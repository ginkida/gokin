package security

import (
	"path/filepath"
	"strings"
)

// IsExecutableConfigPath reports project files that gokin runs commands from or
// takes permissions from: settings, hooks, MCP servers, and the skills, commands
// and agents that can carry both. Workspace trust is granted by path, so a new
// hook in one of these files would take effect without another question.
func IsExecutableConfigPath(path string) bool {
	parts := strings.Split(foldName(filepath.ToSlash(filepath.Clean(path))), "/")
	for i, part := range parts {
		rest := parts[i+1:]
		switch part {
		case ".mcp.json":
			return true
		case ".claude", ".gokin":
			if len(rest) == 0 { // the directory can be copied or moved into place
				return true
			}
			switch rest[0] {
			case "skills", "commands", "agents", "hooks", "settings.json", "settings.local.json", "config.yaml", "hooks.yaml":
				return true
			}
		}
	}
	return false
}
