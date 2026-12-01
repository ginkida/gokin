package permission

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"unicode"

	"gokin/internal/security"

	"mvdan.cc/sh/v3/syntax"
)

func literalBashEditOperands(program string, words []*syntax.Word) ([]bashFileTarget, bool, bool) {
	switch program {
	case "cp", "mv", "mkdir", "touch", "rm", "rmdir":
	default:
		return nil, false, false
	}
	options, parents := true, false
	targets := make([]bashFileTarget, 0, len(words))
	for _, word := range words {
		value, ok := bashStaticWord(word)
		if !ok || value == "" || strings.IndexFunc(value, unicode.IsControl) >= 0 {
			return nil, false, false
		}
		if options && strings.HasPrefix(value, "-") {
			if len(targets) != 0 {
				return nil, false, false
			}
			switch {
			case value == "--":
				options = false
			case program == "mkdir" && value == "-p":
				parents = true
			case program == "rm" && value == "-f":
			default:
				return nil, false, false
			}
			continue
		}
		read := len(targets) == 0 && (program == "cp" || program == "mv")
		targets = append(targets, bashFileTarget{path: value, read: read, write: !read || program == "mv"})
	}
	if len(targets) == 0 || (program == "cp" || program == "mv") && len(targets) != 2 {
		return nil, false, false
	}
	return targets, parents, true
}

// bashEditTargets records both explicit operands and paths implicitly created
// by the utility. These paths also participate in the ordinary Bash rules.
func bashEditTargets(program string, operands []bashFileTarget, cwd string, parents bool) ([]bashFileTarget, bool) {
	targets := make([]bashFileTarget, 0, len(operands)+1)
	for _, operand := range operands {
		path, ok := absolutePermissionTarget(operand.path, cwd)
		if !ok {
			return nil, false
		}
		operand.path = path
		targets = append(targets, operand)
	}
	if program == "cp" || program == "mv" {
		if info, err := os.Stat(targets[1].path); err == nil && info.IsDir() {
			child := filepath.Join(targets[1].path, filepath.Base(targets[0].path))
			targets[1].write = false
			targets = append(targets, bashFileTarget{path: child, write: true})
		}
	}
	if parents {
		for _, target := range targets {
			for parent := filepath.Dir(target.path); parent != filepath.Dir(parent); parent = filepath.Dir(parent) {
				if _, err := os.Lstat(parent); !os.IsNotExist(err) {
					break
				}
				targets = append(targets, bashFileTarget{path: parent, write: true})
			}
		}
	}
	return targets, true
}

type scopedBashBoundaryKey struct{}

func WithScopedBashBoundary(ctx context.Context, allows func(string) bool) context.Context {
	return context.WithValue(ctx, scopedBashBoundaryKey{}, allows)
}

func approvedBashEditTargets(ctx context.Context, args map[string]any, workDir string) []bashFileTarget {
	command, _ := args["command"].(string)
	background, _ := args["run_in_background"].(bool)
	scope, _ := args[ExecutionScopeArg].(map[string]any)
	cwd, _ := scope["cwd"].(string)
	if runtime.GOOS == "windows" || background || !filepath.IsAbs(cwd) || !filepath.IsAbs(workDir) {
		return nil
	}
	roots, _ := scope["sandbox_dirs"].([]string)
	roots = append([]string{workDir}, roots...)
	parsed, err := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(command), "")
	if err != nil || len(parsed.Stmts) != 1 {
		return nil
	}
	stmt := parsed.Stmts[0]
	call, ok := stmt.Cmd.(*syntax.CallExpr)
	if !ok || stmt.Negated || stmt.Background || stmt.Coprocess || stmt.Disown || len(stmt.Redirs) != 0 || len(call.Assigns) != 0 || len(call.Args) == 0 {
		return nil
	}
	program, ok := bashStaticWord(call.Args[0])
	if !ok {
		return nil
	}
	operands, parents, ok := literalBashEditOperands(program, call.Args[1:])
	if !ok {
		return nil
	}
	for _, operand := range operands {
		if strings.Contains(operand.path, "://") || slices.Contains(strings.Split(filepath.ToSlash(operand.path), "/"), "..") {
			return nil
		}
	}
	targets, ok := bashEditTargets(program, operands, cwd, parents)
	if !ok {
		return nil
	}
	copyOrMove := program == "cp" || program == "mv"
	directoryDestination := copyOrMove && len(targets) == 3
	if copyOrMove && (strings.HasSuffix(operands[0].path, "/") || !directoryDestination && strings.HasSuffix(operands[1].path, "/")) {
		return nil
	}
	boundary, _ := ctx.Value(scopedBashBoundaryKey{}).(func(string) bool)
	for index, target := range targets {
		isDestinationDir := index == 1 && directoryDestination
		if !isAutoAcceptedBashPath(target.path, roots, copyOrMove && !isDestinationDir, isDestinationDir) ||
			boundary != nil && !boundary(target.path) {
			return nil
		}
	}
	return targets
}

func isAutoAcceptedBashPath(path string, roots []string, regularOnly, allowRoot bool) bool {
	for _, component := range strings.Split(filepath.ToSlash(path), "/") {
		switch strings.ToLower(component) {
		case ".git", ".claude", ".gokin", ".vscode", ".idea", ".github", ".gitmodules", ".mcp.json", "claude.md", "agents.md":
			return false
		}
	}
	resolved, err := resolvePermissionPath(path)
	if err != nil || resolved != path {
		return false
	}
	if sensitive, _ := security.ClassifySensitivePath(path); sensitive {
		return false
	}
	info, err := os.Lstat(path)
	if err == nil && !info.Mode().IsRegular() && (regularOnly || !info.IsDir()) || err != nil && !os.IsNotExist(err) {
		return false
	}
	for _, root := range roots {
		canonical, err := filepath.EvalSymlinks(root)
		if err != nil {
			continue
		}
		rel, err := filepath.Rel(canonical, path)
		if err == nil && (allowRoot || rel != ".") && filepath.IsLocal(rel) {
			allowed, err := security.IsPathWithinAny(path, []string{canonical})
			return allowed && err == nil
		}
	}
	return false
}
