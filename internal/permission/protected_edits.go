package permission

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"gokin/internal/security"
)

// protectedEditComponent returns the first component of path that automatic
// edit acceptance never covers: repository, editor and agent setup.
func protectedEditComponent(path string) string {
	for _, component := range strings.Split(filepath.ToSlash(path), "/") {
		switch strings.ToLower(strings.ToUpper(component)) {
		case ".git", ".claude", ".gokin", ".vscode", ".idea", ".github", ".gitmodules", ".mcp.json", "claude.md", "agents.md":
			return component
		}
	}
	return ""
}

// acceptEditsRuleTools are the policies the native --permission-mode acceptEdits
// turns to allow. It leaves no other mark, so all of them allowed is the mode.
var acceptEditsRuleTools = []string{"write", "edit", "batch", "refactor", "copy", "move", "mkdir", "delete"}

// acceptsEdits reports the mode of the session itself. Grants of an approved
// plan step or skill are not the mode.
func (m *Manager) acceptsEdits() bool {
	for m.parent != nil {
		m = m.parent
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.sdkMode != "" {
		return m.sdkMode == "acceptEdits"
	}
	return m.enabled && !slices.ContainsFunc(acceptEditsRuleTools, func(tool string) bool {
		return m.rules.ToolPolicies[tool] != LevelAllow
	})
}

// protectedEditTarget returns the path of a file-tool call that needs its own
// approval even though edits are accepted automatically.
func protectedEditTarget(tool string, args map[string]any, workDir string) string {
	var targets []string
	switch tool {
	case "write", "edit", "refactor":
		targets = []string{argString(args, "file_path")}
	case "notebook_edit":
		targets = []string{argString(args, "notebook_path")}
	case "delete", "mkdir":
		targets = []string{argString(args, "path")}
	case "copy":
		targets = []string{argString(args, "destination")}
	case "move":
		targets = []string{argString(args, "source"), argString(args, "destination")}
	case "batch":
		files, _ := args["files"].([]any)
		for _, file := range files {
			target, _ := file.(string)
			targets = append(targets, target)
		}
	default:
		return ""
	}
	for _, target := range targets {
		if protectedEditPath(target, workDir) {
			return target
		}
	}
	// A glob names its files only when it runs. The tools themselves refuse the
	// files Gokin acts on; ask when the pattern spells out a protected place.
	if pattern := argString(args, "pattern"); (tool == "batch" || tool == "refactor") && protectedEditPath(pattern, workDir) {
		return pattern
	}
	return ""
}

func argString(args map[string]any, key string) string {
	value, _ := args[key].(string)
	return strings.TrimSpace(value)
}

func protectedEditPath(target, workDir string) bool {
	if target == "" {
		return false
	}
	path, ok := absolutePermissionTarget(target, workDir)
	if !ok {
		return protectedEditName(target)
	}
	if protectedEditBelow(path, workDir) {
		return true
	}
	resolved, err := resolvePermissionPath(path)
	if err != nil || resolved == path {
		return false
	}
	root, err := resolvePermissionPath(workDir)
	return err == nil && protectedEditBelow(resolved, root)
}

// protectedEditBelow ignores the components of the workspace itself: a managed
// worktree lives below .claude/worktrees.
func protectedEditBelow(path, root string) bool {
	if root != "" && permissionPathWithin(path, root) {
		if relative, err := filepath.Rel(root, path); err == nil {
			path = relative
		}
	}
	return protectedEditName(path)
}

// Only the files Gokin acts on count inside .claude and .gokin: notes and
// worktrees there, like instruction files, are ordinary to a file tool.
func protectedEditName(path string) bool {
	if security.IsExecutableConfigPath(path) {
		return true
	}
	for _, component := range strings.Split(filepath.ToSlash(path), "/") {
		switch strings.ToLower(strings.ToUpper(component)) {
		case ".git", ".vscode", ".idea", ".github", ".gitmodules":
			return true
		}
	}
	return false
}

func protectedEditHint(target, workDir string) string {
	if target == "" {
		return ""
	}
	if path, ok := absolutePermissionTarget(target, workDir); ok {
		target = pathRuleSpecifier(path, workDir)
	}
	return fmt.Sprintf("%s holds repository, editor or agent setup and is not covered by acceptEdits; approve it separately or pass --allowed-tools 'Edit(%s)' to allow", target, target)
}
