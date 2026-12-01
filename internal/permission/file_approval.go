package permission

import (
	"os"
	"path/filepath"
	"strings"
	"unicode"

	"gokin/internal/security"
)

const pathRuleMeta = "\\*?[]{}()"

// SDKFileApprovalRule describes an exact file in the current workspace.
func SDKFileApprovalRule(tool, target, workDir string) (name, pattern string, ok bool) {
	switch tool {
	case "read":
		name = "Read"
	case "edit", "write":
		name = "Edit"
	default:
		return "", "", false
	}
	if target == "" || strings.TrimSpace(target) != target || !filepath.IsAbs(workDir) ||
		strings.HasPrefix(target, "~") || strings.Contains(target, "://") || strings.IndexFunc(target, unicode.IsControl) >= 0 {
		return "", "", false
	}
	absolute, ok := absolutePermissionTarget(target, workDir)
	if !ok {
		return "", "", false
	}
	rel, err := filepath.Rel(workDir, absolute)
	if err != nil || rel == "." || !filepath.IsLocal(rel) {
		realRoot, ok := workspaceLiteralPath(workDir, ".")
		if !ok {
			return "", "", false
		}
		rel, err = filepath.Rel(realRoot, absolute)
		if err != nil || rel == "." || !filepath.IsLocal(rel) {
			return "", "", false
		}
	}
	if info, err := os.Stat(absolute); err == nil && !info.Mode().IsRegular() {
		return "", "", false
	}
	expected, ok := workspaceLiteralPath(workDir, rel)
	resolved, err := resolvePermissionPath(absolute)
	if !ok || err != nil || resolved != expected {
		return "", "", false
	}
	if sensitive, _ := security.ClassifySensitivePath(resolved); sensitive {
		return "", "", false
	}
	var escaped strings.Builder
	escaped.WriteByte('/')
	for _, r := range filepath.ToSlash(rel) {
		if strings.ContainsRune(pathRuleMeta, r) {
			escaped.WriteByte('\\')
		}
		escaped.WriteRune(r)
	}
	pattern = escaped.String()
	if _, err := canonicalTemporaryToolRule(name+"("+pattern+")", true, "file approval"); err != nil {
		return "", "", false
	}
	return name, pattern, true
}

func workspaceLiteralPath(root, relative string) (string, bool) {
	if !filepath.IsAbs(root) {
		return "", false
	}
	resolvedRoot, err := resolvePermissionPath(root)
	if err != nil {
		return "", false
	}
	return filepath.Join(resolvedRoot, relative), true
}

func literalPathPattern(pattern string) (string, bool) {
	var literal strings.Builder
	for i := 0; i < len(pattern); i++ {
		ch := pattern[i]
		if ch == '\\' {
			i++
			if i == len(pattern) || !strings.ContainsRune(pathRuleMeta, rune(pattern[i])) {
				return "", false
			}
			ch = pattern[i]
		} else if strings.ContainsRune(pathRuleMeta, rune(ch)) {
			return "", false
		}
		literal.WriteByte(ch)
	}
	return literal.String(), true
}

func restrictLiteralEditAllow(name, pattern, tool string) bool {
	tool = canonicalGrantToolName(tool)
	if name != "edit" || tool == "edit" || tool == "write" ||
		!strings.HasPrefix(pattern, "/") || strings.HasPrefix(pattern, "//") {
		return false
	}
	_, literal := literalPathPattern(pattern)
	return literal
}

func matchesWorkspaceLiteralApproval(pattern, target, workDir, patternDir string) (matched, handled bool) {
	relative, ok := strings.CutPrefix(pattern, "/")
	if !ok || strings.HasPrefix(relative, "/") {
		return false, false
	}
	literal, ok := literalPathPattern(relative)
	if !ok {
		return false, false
	}
	literal = filepath.FromSlash(literal)
	expected, ok := workspaceLiteralPath(patternDir, literal)
	absolute, valid := absolutePermissionTarget(target, workDir)
	if !ok || !valid || (absolute != expected && absolute != filepath.Join(patternDir, literal)) {
		return false, true
	}
	if info, err := os.Stat(absolute); err == nil && !info.Mode().IsRegular() {
		return false, true
	}
	resolved, err := resolvePermissionPath(absolute)
	return err == nil && resolved == expected, true
}
