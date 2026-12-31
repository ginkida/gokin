package permission

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/bmatcuk/doublestar/v4"
)

// Settings-file ask and deny patterns share one ordered relative group.
// Source-anchored rules are evaluated independently of that group.
func relativeFileRulePattern(behavior Level, pattern string) (string, bool, error) {
	relative, exclude := strings.CutPrefix(pattern, "!")
	if behavior == LevelAllow {
		if exclude {
			return "", false, fmt.Errorf("permission allow rules do not support exclusions")
		}
		return "", false, nil
	}
	if !exclude && (strings.HasPrefix(relative, "/") || strings.HasPrefix(relative, "~/")) {
		return "", false, nil
	}
	relative = strings.TrimPrefix(relative, "./")
	relative = strings.TrimRight(relative, "/")
	// A negation never anchors outside the working directory. Unusable
	// exclusions have no effect on the surrounding restrictions.
	if relative == "" || strings.HasPrefix(relative, "/") || strings.HasPrefix(relative, "~/") ||
		relative == ".." || strings.HasPrefix(relative, "../") || strings.Contains(relative, "/../") {
		return "", exclude, nil
	}
	if !strings.HasPrefix(relative, "**/") {
		relative = "**/" + relative
	}
	if !doublestar.ValidatePattern(relative) {
		return "", false, fmt.Errorf("invalid relative permission path pattern")
	}
	return relative, exclude, nil
}

func relativeFileRulesMatch(rules []FileToolRule, tool string, args map[string]any, workDir string) bool {
	if workDir == "" {
		return false
	}
	tool = canonicalGrantToolName(tool)
	if !readRuleTools[tool] && !editRuleTools[tool] {
		return false
	}
	targets, complete, _ := permissionPathTargets(tool, args, workDir)
	if !complete || len(targets) == 0 {
		// An opaque edit cannot use a path exception because its targets
		// are unknown at the point where permission is checked.
		for _, rule := range rules {
			if !rule.exclude && editRuleTools[tool] {
				return true
			}
		}
		return false
	}
	resolvedRoot, _ := resolvePermissionPath(workDir)
	for _, target := range targets {
		absolute, ok := absolutePermissionTarget(target, workDir)
		if !ok {
			continue
		}
		if relativeFileRuleTargetMatches(rules, absolute, workDir) {
			return true
		}
		if resolved, err := resolvePermissionPath(absolute); err == nil && resolvedRoot != "" &&
			relativeFileRuleTargetMatches(rules, resolved, resolvedRoot) {
			return true
		}
		if tool != "read" && relativeFileRuleCouldReachDescendant(rules, absolute, workDir) {
			return true
		}
	}
	return false
}

func relativeFileRuleTargetMatches(rules []FileToolRule, target, root string) bool {
	relative, err := filepath.Rel(foldPermissionPath(root), foldPermissionPath(target))
	if err != nil || relative == "." || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return false
	}
	relative = filepath.ToSlash(relative)
	// An exclusion lifts a restriction, so like an allow it needs the exact path.
	exact, _ := filepath.Rel(root, target)
	exact = filepath.ToSlash(exact)
	var targetIsDir *bool
	for candidate := relative; candidate != "." && candidate != "/"; candidate, exact = path.Dir(candidate), path.Dir(exact) {
		restricted := false
		for _, rule := range rules {
			pattern, name := foldPermissionPath(rule.relative), candidate
			if rule.exclude {
				pattern, name = rule.relative, exact
			}
			if matched, _ := doublestar.Match(pattern, name); matched {
				if rule.directoryOnly && candidate == relative {
					if targetIsDir == nil {
						info, err := os.Stat(target)
						isDir := err == nil && info.IsDir()
						targetIsDir = &isDir
					}
					if !*targetIsDir {
						continue
					}
				}
				restricted = !rule.exclude
			}
		}
		if restricted {
			return true
		}
	}
	return false
}

// Keep the existing conservative check for operations whose result or effect
// may reach a restricted descendant of the supplied path.
func relativeFileRuleCouldReachDescendant(rules []FileToolRule, target, root string) bool {
	if target != root && !permissionPathWithin(foldPermissionPath(target), foldPermissionPath(root)) {
		return false
	}
	for _, rule := range rules {
		if rule.exclude {
			continue
		}
		pattern := strings.TrimPrefix(rule.relative, "**/")
		if permissionOperationMayReachPattern(pattern, target, root, root, "glob") &&
			!relativeFileRuleTargetMatches([]FileToolRule{rule}, target, root) {
			return true
		}
	}
	return false
}
