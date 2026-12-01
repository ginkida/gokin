package context

import (
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"gokin/internal/tools"

	"github.com/bmatcuk/doublestar/v4"
	"gopkg.in/yaml.v3"
)

type pathRule struct {
	base, id, text string
	patterns       []string
}

func newPathRule(base, source, text string, patterns []string) pathRule {
	sum := sha256.Sum256([]byte(base + "\x00" + source + "\x00" + text))
	return pathRule{base: base, id: hex.EncodeToString(sum[:]), text: text, patterns: patterns}
}

// MatchingPathRules returns a snapshot for an already authorized file access.
func (m *ProjectMemory) MatchingPathRules(file string) []tools.PathRuleContext {
	m.mu.RLock()
	rules := m.pathRules
	m.mu.RUnlock()
	if len(rules) == 0 || !filepath.IsAbs(file) {
		return nil
	}
	resolved, err := filepath.EvalSymlinks(file)
	if os.IsNotExist(err) {
		if parent, parentErr := filepath.EvalSymlinks(filepath.Dir(file)); parentErr == nil {
			resolved, err = filepath.Join(parent, filepath.Base(file)), nil
		}
	}
	if err != nil {
		return nil
	}
	var matches []tools.PathRuleContext
	for _, rule := range rules {
		if !pathContained(resolved, rule.base) || resolved == rule.base {
			continue
		}
		relative, err := filepath.Rel(rule.base, resolved)
		if err != nil {
			continue
		}
		if pathMatchesAnyPattern(relative, rule.patterns) {
			matches = append(matches, tools.PathRuleContext{ID: rule.id, Text: rule.text})
		}
	}
	return matches
}

func containedClaudeRulePaths(base, directory string) []string {
	root, err := canonicalInstructionRoot(base)
	if err != nil {
		return nil
	}
	rulesDir, err := canonicalInstructionRoot(directory)
	if err != nil || !pathContained(rulesDir, root) {
		return nil
	}
	var paths []string
	visited := 0
	_ = filepath.WalkDir(rulesDir, func(path string, entry fs.DirEntry, err error) error {
		visited++
		if visited > 4096 || len(paths) >= maxProjectRuleFiles {
			return filepath.SkipAll
		}
		if err == nil && !entry.IsDir() && filepath.Ext(entry.Name()) == ".md" {
			paths = append(paths, path)
		}
		return nil
	})
	return paths
}

// A nil pattern slice marks a global rule. An explicitly empty or invalid
// path list must never promote a scoped rule into the startup prompt.
func parseClaudeRule(text string) (string, []string) {
	first, rest, _ := strings.Cut(text, "\n")
	if strings.TrimSuffix(first, "\r") != "---" {
		return text, nil
	}
	var metadata strings.Builder
	for rest != "" {
		line, remaining, _ := strings.Cut(rest, "\n")
		if strings.TrimSpace(line) == "---" {
			var fields map[string]yaml.Node
			if err := yaml.Unmarshal([]byte(metadata.String()), &fields); err != nil {
				return "", nil
			}
			body := strings.TrimSpace(remaining)
			if node, scoped := fields["paths"]; scoped {
				return body, claudeRulePatterns(node)
			}
			return body, nil
		}
		metadata.WriteString(line)
		metadata.WriteByte('\n')
		rest = remaining
	}
	return "", nil
}

func claudeRulePatterns(node yaml.Node) []string {
	var raw []string
	switch node.Kind {
	case yaml.SequenceNode:
		for _, item := range node.Content {
			if item.Kind == yaml.ScalarNode && item.Tag == "!!str" {
				raw = append(raw, item.Value)
			}
		}
	case yaml.ScalarNode:
		if node.Tag == "!!str" {
			raw = splitRulePatterns(node.Value)
		}
	}
	patterns := make([]string, 0)
	braceBudget := 1000
	for _, pattern := range raw {
		pattern = strings.TrimSpace(pattern)
		if pattern == "" || len(pattern) > 512 || strings.ContainsRune(pattern, 0) {
			continue
		}
		anchored := strings.HasPrefix(pattern, "/") || strings.HasPrefix(pattern, "./")
		pattern = strings.TrimPrefix(strings.TrimPrefix(pattern, "./"), "/")
		if pattern == "" || !doublestar.ValidatePattern(pattern) {
			continue
		}
		if !anchored && !strings.Contains(pattern, "/") {
			pattern = "**/" + pattern
		}
		_, weight := rulePatternSeparators(pattern)
		if weight > braceBudget {
			continue
		}
		braceBudget -= weight
		patterns = append(patterns, pattern)
		if len(patterns) >= 128 {
			break
		}
	}
	return patterns
}

func splitRulePatterns(value string) []string {
	commas, _ := rulePatternSeparators(value)
	patterns := make([]string, 0, len(commas)+1)
	start := 0
	for _, end := range commas {
		patterns = append(patterns, value[start:end])
		start = end + 1
	}
	return append(patterns, value[start:])
}

// Count brace alternatives conservatively while keeping commas inside a
// brace group or character class out of the scalar list separators.
func rulePatternSeparators(value string) (commas []int, weight int) {
	var groups []int
	escaped, bracket := false, false
	for i, char := range value {
		switch {
		case escaped:
			escaped = false
		case char == '\\':
			escaped = true
		case bracket:
			bracket = char != ']'
		case char == '[':
			bracket = true
		case char == '{':
			groups = append(groups, 1)
		case char == '}' && len(groups) != 0:
			choices := groups[len(groups)-1]
			if weight == 0 {
				weight = 1
			}
			weight = min(1001, weight*choices)
			groups = groups[:len(groups)-1]
		case char == ',':
			if len(groups) == 0 {
				commas = append(commas, i)
			} else {
				groups[len(groups)-1]++
			}
		}
	}
	return commas, weight
}
