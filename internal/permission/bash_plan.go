package permission

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"gokin/internal/gitexec"
	"gokin/internal/security"

	"mvdan.cc/sh/v3/syntax"
)

type sdkPlanReadDeniesKey struct{}

type planReadOperand struct {
	path       string
	list       bool
	repository bool
}

var planSedPrint = regexp.MustCompile(`^([0-9]+|\$)(,([0-9]+|\$))?p$`)

func sdkPlanReadDenied(ctx context.Context, target bashFileTarget, workDir string, rules *Rules, run RunToolRules, files FileToolPolicy) bool {
	args := map[string]any{"file_path": target.path}
	denies, _ := ctx.Value(sdkPlanReadDeniesKey{}).([]string)
	return rules.GetPolicy("read") != LevelAllow ||
		TemporaryToolRulesDenyWithIdentity(ctx, denies, "read", args, workDir) ||
		TemporaryToolRulesDenyWithIdentity(ctx, run.Deny, "read", args, workDir) ||
		TemporaryToolRulesDenyWithIdentity(ctx, run.Ask, "read", args, workDir) ||
		files.matches(ctx, LevelDeny, "read", args, workDir) || files.matches(ctx, LevelAsk, "read", args, workDir)
}

// sdkPlanBashTargets checks the complete shell expression and returns its
// literal file reads and immediate directory entries. An empty non-nil slice
// covers commands like pwd.
func sdkPlanBashTargets(ctx context.Context, args map[string]any, workDir string) []bashFileTarget {
	command, _ := args["command"].(string)
	background, _ := args["run_in_background"].(bool)
	scope, _ := args[ExecutionScopeArg].(map[string]any)
	cwd, _ := scope["cwd"].(string)
	managed, _ := scope["managed_workspace_apply_back"].(bool)
	managedRoot, _ := scope["workspace_root"].(string)
	boundary, _ := ctx.Value(scopedBashBoundaryKey{}).(func(string) bool)
	if !SDKPlanShellAvailable(ctx) || background || boundary == nil || !filepath.IsAbs(cwd) || !filepath.IsAbs(workDir) ||
		managed && cwd != managedRoot || !boundary(cwd) {
		return nil
	}
	if resolved, err := filepath.EvalSymlinks(cwd); err != nil || resolved != cwd {
		return nil
	}
	targets := make([]bashFileTarget, 0)
	visit := func(operand planReadOperand) bool {
		path, _ := absolutePermissionTarget(operand.path, cwd)
		if strings.Contains(operand.path, "://") || slices.Contains(strings.Split(operand.path, "/"), "..") || !boundary(path) || security.IsSecretPath(path) {
			return false
		}
		if sensitive, _ := security.ClassifySensitivePath(path); sensitive {
			return false
		}
		if resolved, err := filepath.EvalSymlinks(path); err != nil || resolved != path {
			return false
		}
		info, err := os.Stat(path)
		if err != nil || !info.Mode().IsRegular() && !((operand.list || operand.repository) && info.IsDir()) {
			return false
		}
		targets = append(targets, bashFileTarget{path: path, read: true})
		if operand.list && info.IsDir() {
			entries, err := os.ReadDir(path)
			if err != nil {
				return false
			}
			for _, entry := range entries {
				child := filepath.Join(path, entry.Name())
				if sensitive, _ := security.ClassifySensitivePath(child); sensitive || security.IsSecretPath(child) {
					return false
				}
				targets = append(targets, bashFileTarget{path: child, read: true})
			}
		}
		return true
	}
	gitCtx := ctx
	var release func()
	defer func() {
		if release != nil {
			release()
		}
	}()
	repoVisited := false
	if !walkSDKPlanCommand(command, func(_ *syntax.CallExpr, words []string) bool {
		if words[0] != "git" {
			return sdkPlanBashOperands(words[0], words[1:], visit)
		}
		gitArgs, ok := sdkPlanGitWords(words)
		if !ok {
			return false
		}
		if !repoVisited {
			if !visit(planReadOperand{path: cwd, repository: true}) {
				return false
			}
			if gitexec.PlanDirectory(gitCtx) == "" {
				dir, cleanup, err := gitexec.PlanRepository(cwd)
				if err != nil {
					return false
				}
				gitCtx, release = gitexec.WithPlanDirectory(gitCtx, dir), cleanup
			}
			repoVisited = true
		}
		return visitPlanGitPaths(gitCtx, cwd, gitArgs, boundary, &targets)
	}) {
		return nil
	}
	return targets
}

func walkSDKPlanCommand(command string, visit func(*syntax.CallExpr, []string) bool) bool {
	if len(command) > 64<<10 || !utf8.ValidString(command) || strings.ContainsAny(command, "\x00\r\n") {
		return false
	}
	parsed, err := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(command), "")
	return err == nil && len(parsed.Stmts) == 1 && walkSDKPlanBash(parsed.Stmts[0], visit)
}

func walkSDKPlanBash(stmt *syntax.Stmt, visit func(*syntax.CallExpr, []string) bool) bool {
	if stmt.Negated || stmt.Background || stmt.Coprocess || stmt.Disown || len(stmt.Redirs) != 0 {
		return false
	}
	switch call := stmt.Cmd.(type) {
	case *syntax.BinaryCmd:
		return !stmt.Semicolon.IsValid() && (call.Op == syntax.Pipe || call.Op == syntax.AndStmt) && walkSDKPlanBash(call.X, visit) && walkSDKPlanBash(call.Y, visit)
	case *syntax.CallExpr:
		if len(call.Assigns) != 0 || len(call.Args) == 0 {
			return false
		}
		words := make([]string, 0, len(call.Args))
		for _, word := range call.Args {
			value, ok := bashStaticWord(word)
			if !ok {
				return false
			}
			words = append(words, value)
		}
		return (!stmt.Semicolon.IsValid() || words[0] == "git") && visit(call, words)
	default:
		return false
	}
}

func sdkPlanBashOperands(program string, args []string, visit func(planReadOperand) bool) bool {
	var switches, values string
	switch program {
	case "pwd":
		switches = "L P --logical --physical"
	case "cat", "head", "tail", "wc":
		switches, values, _ = inspectionLiteralFileOptions(program)
	case "grep":
		switches = "a b c E F h H i I n o q s v w x --text --count --extended-regexp --fixed-strings --ignore-case --line-number --only-matching --quiet --invert-match --word-regexp --line-regexp"
	case "ls":
		switches = "a A 1 --all --almost-all"
	case "sed":
		files, ok := planSedFiles(args)
		if !ok {
			return false
		}
		args = files
	case "find":
		return len(args) == 5 && args[0] != "" && !strings.HasPrefix(args[0], "-") &&
			args[0] != "!" && args[0] != "(" && args[0] != ")" && args[0] != "," &&
			args[1] == "-maxdepth" && args[2] == "1" && args[3] == "-name" &&
			visit(planReadOperand{path: args[0], list: true})
	default:
		return false
	}
	operands, ok := inspectionOptions(args, switches, values)
	if !ok {
		return false
	}
	if program == "pwd" {
		return len(operands) == 0
	}
	if program == "grep" {
		if len(operands) == 0 {
			return false
		}
		operands = operands[1:]
	}
	if program == "ls" && len(operands) == 0 {
		operands = []string{"."}
	}
	for _, operand := range operands {
		if operand == "-" && program != "ls" {
			continue
		}
		if operand == "" || !visit(planReadOperand{path: operand, list: program == "ls"}) {
			return false
		}
	}
	return true
}

func planSedFiles(args []string) ([]string, bool) {
	if len(args) < 2 || args[0] != "-n" || !planSedPrint.MatchString(args[1]) {
		return nil, false
	}
	// The execution parser treats trailing option-like arguments as options on
	// some platforms, so reject them except for stdin and a leading separator.
	files := args[2:]
	if len(files) > 0 && files[0] == "--" {
		files = files[1:]
	}
	for _, file := range files {
		if file != "-" && strings.HasPrefix(file, "-") {
			return nil, false
		}
	}
	return files, true
}
