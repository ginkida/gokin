package context

import (
	"maps"
	"os"
	"path/filepath"
	"strings"

	"gokin/internal/claudesources"
	"gokin/internal/hooks"
	"gokin/internal/tools"

	"github.com/bmatcuk/doublestar/v4"
)

func instructionDirectories(workDir string) []string {
	dirs := []string{workDir}
	for dir := workDir; len(dirs) < maxInstructionWatchPaths; {
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dirs = append(dirs, parent)
		dir = parent
	}
	return dirs
}

func (m *ProjectMemory) agentsInstructionPaths(dir string) []string {
	paths := []string{filepath.Join(dir, "AGENTS.md")}
	claude := filepath.Join(dir, ".claude")
	if !m.isClaudeUserDir(claude) {
		paths = append(paths, filepath.Join(claude, "AGENTS.md"))
	}
	return paths
}

func (m *ProjectMemory) hasClaudeInstruction(dirs []string, policy hooks.ClaudeInstructionPolicy) bool {
	excluded := claudeInstructionExcluder(policy)
	for _, dir := range dirs {
		root, err := canonicalInstructionRoot(dir)
		if err != nil {
			continue
		}
		// Fallback checks presence even when the local source is disabled.
		// Presence does not authorize loading the file's contents.
		for _, name := range m.folderClaudeInstructionPaths(dir, true) {
			if (excluded == nil || !excluded(name)) && safeProjectInstructionPath(name, root) {
				return true
			}
		}
	}
	return false
}

func (m *ProjectMemory) folderClaudeInstructionPaths(dir string, includeDisabled bool) []string {
	var paths []string
	if includeDisabled || m.claudeSources.Includes(claudesources.Project) {
		paths = append(paths, filepath.Join(dir, "CLAUDE.md"))
		claude := filepath.Join(dir, ".claude")
		if !m.isClaudeUserDir(claude) {
			paths = append(paths, filepath.Join(claude, "CLAUDE.md"))
		}
	}
	if includeDisabled || m.claudeSources.Includes(claudesources.Local) {
		paths = append(paths, filepath.Join(dir, "CLAUDE.local.md"))
	}
	return paths
}

func claimAgentsInstruction(seen map[string]bool, resolvedPath string) bool {
	if seen == nil || filepath.Base(resolvedPath) != "AGENTS.md" {
		return true
	}
	if seen[resolvedPath] {
		return false
	}
	seen[resolvedPath] = true
	return true
}

func claudeInstructionExcluder(policy hooks.ClaudeInstructionPolicy) func(string) bool {
	if len(policy.Exclude) == 0 {
		return nil
	}
	var patterns []string
	braceBudget := 1000
	for _, pattern := range policy.Exclude {
		pattern = filepath.ToSlash(strings.TrimSpace(pattern))
		_, weight := rulePatternSeparators(pattern)
		if pattern != "" && weight <= braceBudget && doublestar.ValidatePattern(pattern) {
			patterns = append(patterns, pattern)
			braceBudget -= weight
		}
	}
	return func(path string) bool {
		canonical, _ := filepath.EvalSymlinks(path)
		candidates := []string{path, canonical}
		// The native compatibility spellings can name the same inode on a
		// case-insensitive volume. Do not reintroduce an excluded document
		// through that alias, or exclude two distinct files on a case-sensitive one.
		if base := filepath.Base(path); base == "Claude.md" || base == "CLAUDE.md" {
			alternate := "CLAUDE.md"
			if base == alternate {
				alternate = "Claude.md"
			}
			alias := filepath.Join(filepath.Dir(path), alternate)
			if currentInfo, currentErr := os.Stat(path); currentErr == nil {
				if aliasInfo, aliasErr := os.Stat(alias); aliasErr == nil && os.SameFile(currentInfo, aliasInfo) {
					candidates = append(candidates, alias)
				}
			}
		}
		for _, candidate := range candidates {
			if candidate == "" {
				continue
			}
			for _, pattern := range patterns {
				if matched, _ := doublestar.Match(pattern, filepath.ToSlash(candidate)); matched {
					return true
				}
			}
		}
		return false
	}
}

// InstructionsForFile supplies scoped rules for any covered access, plus
// directory instructions after a successful model Read.
func (m *ProjectMemory) InstructionsForFile(file string, discoverDirectory bool) []tools.PathRuleContext {
	matches := m.MatchingPathRules(file)
	if !discoverDirectory || !filepath.IsAbs(file) {
		return matches
	}
	m.mu.RLock()
	root, policy, seen := m.projectRoot, m.claudePolicy, maps.Clone(m.loadedAgents)
	agentsEnabled := m.agentsEnabled
	m.mu.RUnlock()
	if root == "" || !m.claudeSources.Includes(claudesources.Project) && !m.claudeSources.Includes(claudesources.Local) {
		return matches
	}
	file, err := filepath.EvalSymlinks(file)
	if err != nil || !pathContained(file, root) {
		return matches
	}
	dir := filepath.Dir(file)
	var dirs []string
	for current := dir; current != root && len(dirs) < 32; current = filepath.Dir(current) {
		dirs = append(dirs, current)
	}
	excluded := claudeInstructionExcluder(policy)
	totalBytes := 0
	for i := len(dirs) - 1; i >= 0; i-- {
		current := dirs[i]
		paths := m.folderClaudeInstructionPaths(current, false)
		if agentsEnabled && m.claudeSources.Includes(claudesources.Project) &&
			(policy.Mode == hooks.ClaudeInstructionBoth || !m.hasClaudeInstruction([]string{current}, policy)) {
			paths = append(paths, m.agentsInstructionPaths(current)...)
		}
		ruleFiles := make(map[string]bool)
		if m.claudeSources.Includes(claudesources.Project) {
			for _, path := range containedClaudeRulePaths(current, filepath.Join(current, ".claude", "rules")) {
				ruleFiles[path] = true
				paths = append(paths, path)
			}
		}
		for _, path := range paths {
			if excluded != nil && excluded(path) {
				continue
			}
			content, resolved, err := readInstructionFile(path, root, true)
			if err != nil {
				continue
			}
			text := strings.TrimSpace(content)
			if ruleFiles[path] {
				body, patterns := parseClaudeRule(text)
				relative, err := filepath.Rel(current, file)
				if err != nil || patterns != nil && !pathMatchesAnyPattern(relative, patterns) {
					continue
				}
				text = body
			}
			text = expandInstructionDocument(instructionIncludePolicy{containmentRoot: root, excluded: excluded, loadedAgents: seen}, resolved, text)
			if text == "" {
				continue
			}
			totalBytes += len(text)
			if totalBytes > maxExpandedInstructionBytes || len(matches) >= maxProjectRuleFiles {
				return matches
			}
			id := newPathRule(current, resolved, text, nil).id
			matches = append(matches, tools.PathRuleContext{ID: id, Text: text})
		}
	}
	return matches
}

func pathMatchesAnyPattern(relative string, patterns []string) bool {
	for _, pattern := range patterns {
		if matched, _ := doublestar.Match(pattern, filepath.ToSlash(relative)); matched {
			return true
		}
	}
	return false
}
