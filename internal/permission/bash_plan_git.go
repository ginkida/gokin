package permission

import (
	"context"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"gokin/internal/gitexec"
	"gokin/internal/security"

	"mvdan.cc/sh/v3/syntax"
)

// RewriteSDKPlanGit replaces Git calls in a scoped plan command with
// invocations against the same isolated repository snapshot.
func RewriteSDKPlanGit(command string, render func([]string) string) (string, bool) {
	type gitCall struct {
		start, end int
		args       []string
	}
	var calls []gitCall
	if !walkSDKPlanCommand(command, func(call *syntax.CallExpr, words []string) bool {
		if words[0] != "git" {
			return sdkPlanBashOperands(words[0], words[1:], func(planReadOperand) bool { return true })
		}
		args, ok := sdkPlanGitWords(words)
		if ok {
			calls = append(calls, gitCall{int(call.Pos().Offset()), int(call.End().Offset()), args})
		}
		return ok
	}) || len(calls) == 0 {
		return command, false
	}
	var rewritten strings.Builder
	end := 0
	for _, call := range calls {
		rewritten.WriteString(command[end:call.start])
		rewritten.WriteString(render(call.args))
		end = call.end
	}
	rewritten.WriteString(command[end:])
	return rewritten.String(), true
}

func sdkPlanGitWords(words []string) ([]string, bool) {
	if len(words) < 2 || words[0] != "git" {
		return nil, false
	}
	verb, flags := words[1], words[2:]
	var paths []string
	if separator := slices.Index(flags, "--"); separator >= 0 {
		var valid bool
		paths, valid = normalizePlanGitPaths(flags[separator+1:])
		if !valid {
			return nil, false
		}
		flags = flags[:separator]
	}
	var allowed []string
	gitArgs := []string{verb, "--ignore-submodules=all"}
	switch verb {
	case "status":
		gitArgs = append(gitArgs, "--no-renames")
		allowed = []string{"--short", "-s", "--branch", "-b", "--porcelain", "--porcelain=v1", "--porcelain=v2"}
	case "diff":
		gitArgs = append(gitArgs, "--no-ext-diff", "--no-textconv", "--no-renames")
		allowed = []string{"--stat", "--numstat", "--name-only", "--name-status", "--shortstat", "--cached", "--staged", "--no-ext-diff", "--no-textconv"}
	default:
		return nil, false
	}
	for _, flag := range flags {
		if !slices.Contains(allowed, flag) {
			return nil, false
		}
	}
	gitArgs = append(gitArgs, flags...)
	if len(paths) > 0 {
		gitArgs = append(gitArgs, "--")
		gitArgs = append(gitArgs, paths...)
	}
	return gitArgs, true
}

func normalizePlanGitPaths(paths []string) ([]string, bool) {
	if len(paths) > 128 {
		return nil, false
	}
	var cleaned []string
	wholeTree := false
	hasExclusion := false
	for _, arg := range paths {
		path, magic := arg, "literal"
		switch {
		case strings.HasPrefix(arg, ":("):
			modifiers, rest, ok := strings.Cut(arg[2:], ")")
			if !ok {
				return nil, false
			}
			switch modifiers {
			case "glob", "exclude", "literal":
				magic = modifiers
			case "exclude,glob", "glob,exclude":
				magic = "exclude,glob"
			case "exclude,literal", "literal,exclude":
				magic = "exclude,literal"
			default:
				return nil, false
			}
			path = rest
		case strings.HasPrefix(arg, ":!") || strings.HasPrefix(arg, ":^"):
			magic, path = "exclude", arg[2:]
		}
		if !filepath.IsLocal(path) || strings.HasPrefix(path, ":") || strings.Contains(path, "://") {
			return nil, false
		}
		for _, component := range strings.Split(path, "/") {
			if component == ".." || strings.EqualFold(component, ".git") {
				return nil, false
			}
		}
		if magic == "literal" || magic == "exclude,literal" {
			path = filepath.Clean(path)
		} else if filepath.Clean(path) != path || path == "." {
			return nil, false
		}
		wholeTree = wholeTree || magic == "literal" && path == "."
		hasExclusion = hasExclusion || strings.HasPrefix(magic, "exclude")
		cleaned = append(cleaned, ":("+magic+")"+path)
	}
	if wholeTree && !hasExclusion {
		return nil, true
	}

	slices.Sort(cleaned)
	return slices.Compact(cleaned), true
}

func visitPlanGitPaths(ctx context.Context, workDir string, gitArgs []string, boundary func(string) bool, targets *[]bashFileTarget) bool {
	var paths []string
	if sep := slices.Index(gitArgs, "--"); sep >= 0 {
		paths = gitArgs[sep+1:]
	}
	// A recursive walk of a positive literal operand would inspect entries
	// removed by an exclusion. Delegate those selections to Git first.
	useMatcher := slices.ContainsFunc(paths, func(path string) bool {
		return !strings.HasPrefix(path, ":(literal)")
	})
	seen := make(map[string]bool)
	add := func(path string) bool {
		if seen[path] {
			return true
		}
		if len(seen) >= 8192 || !boundary(path) || security.IsSecretPath(path) {
			return false
		}
		if sensitive, _ := security.ClassifySensitivePath(path); sensitive {
			return false
		}
		seen[path] = true
		*targets = append(*targets, bashFileTarget{path: path, read: true})
		return true
	}
	walk := func(path string, entry fs.DirEntry, err error) error {
		if err != nil || ctx.Err() != nil {
			return fs.ErrPermission
		}
		if path == workDir {
			return nil
		}
		if path == filepath.Join(workDir, ".git") {
			if entry.IsDir() {
				return filepath.SkipDir
			}
			if entry.Type().IsRegular() {
				return nil
			}
		}
		if entry.Name() == ".git" || !entry.IsDir() && !entry.Type().IsRegular() || !add(path) {
			return fs.ErrPermission
		}
		return nil
	}
	if len(paths) == 0 {
		if err := filepath.WalkDir(workDir, walk); err != nil {
			return false
		}
	}
	for _, path := range paths {
		if useMatcher {
			break
		}
		path = strings.TrimPrefix(path, ":(literal)")
		entry := filepath.Join(workDir, path)
		// Check each parent even for paths that exist only in Git history.
		for parent := filepath.Dir(entry); parent != workDir; parent = filepath.Dir(parent) {
			info, err := os.Lstat(parent)
			if err == nil && !info.IsDir() || err != nil && !os.IsNotExist(err) || !add(parent) {
				return false
			}
		}
		if !add(entry) {
			return false
		}
		if _, err := os.Lstat(entry); os.IsNotExist(err) {
			continue
		}
		if err := filepath.WalkDir(entry, walk); err != nil {
			return false
		}
	}
	dir := gitexec.PlanDirectory(ctx)
	if dir == "" {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if useMatcher {
		return visitPlanGitPatternPaths(ctx, workDir, dir, paths, add)
	}
	commands := [][]string{{"ls-files", "--cached", "-z"}}
	if err := gitexec.PlanCommand(ctx, workDir, dir, "rev-parse", "--verify", "--quiet", "HEAD").Run(); err == nil {
		commands = append(commands, []string{"ls-tree", "-r", "--name-only", "-z", "HEAD"})
	} else if exit, ok := err.(interface{ ExitCode() int }); !ok || exit.ExitCode() != 1 || ctx.Err() != nil {
		return false
	}
	for _, args := range commands {
		matches, ok := readPlanGitPaths(gitexec.PlanCommand(ctx, workDir, dir, args...))
		if !ok {
			return false
		}
		for _, path := range matches {
			selected := len(paths) == 0 || slices.ContainsFunc(paths, func(scope string) bool {
				scope = strings.TrimPrefix(scope, ":(literal)")
				return path == scope || strings.HasPrefix(path, scope+"/")
			})
			if selected && !add(filepath.Join(workDir, path)) {
				return false
			}
		}
	}
	return true
}

// Use Git's own matcher against both indexes. ls-tree's path filter does not
// implement all pathspec modifiers, so materialize HEAD into a private index.
func visitPlanGitPatternPaths(ctx context.Context, workDir, dir string, patterns []string, add func(string) bool) bool {
	args := append([]string{"ls-files", "--cached", "--others", "-z", "--"}, patterns...)
	working := gitexec.PlanCommand(ctx, workDir, dir, args...)
	workPaths, ok := readPlanGitPaths(working)
	if !ok {
		return false
	}
	check := func(paths []string) bool {
		for _, path := range paths {
			for _, component := range strings.Split(path, "/") {
				if strings.EqualFold(component, ".git") {
					return false
				}
			}
			full := filepath.Join(workDir, path)
			info, err := os.Lstat(full)
			if err == nil && !info.Mode().IsRegular() || err != nil && !os.IsNotExist(err) || !add(full) {
				return false
			}
			for parent := filepath.Dir(full); parent != workDir; parent = filepath.Dir(parent) {
				info, err := os.Lstat(parent)
				if err == nil && !info.IsDir() || err != nil && !os.IsNotExist(err) || !add(parent) {
					return false
				}
			}
		}
		return true
	}
	if !check(workPaths) {
		return false
	}
	if err := gitexec.PlanCommand(ctx, workDir, dir, "rev-parse", "--verify", "--quiet", "HEAD").Run(); err != nil {
		exit, ok := err.(*exec.ExitError)
		return ok && exit.ExitCode() == 1 && ctx.Err() == nil
	}
	temp, err := os.MkdirTemp(dir, "head-index-")
	if err != nil {
		return false
	}
	defer os.RemoveAll(temp)
	index := "GIT_INDEX_FILE=" + filepath.Join(temp, "index")
	readTree := gitexec.PlanCommand(ctx, workDir, dir, "read-tree", "HEAD")
	readTree.Env = append(readTree.Env, index)
	if err := readTree.Run(); err != nil {
		return false
	}
	head := gitexec.PlanCommand(ctx, workDir, dir, append([]string{"ls-files", "--cached", "-z", "--"}, patterns...)...)
	head.Env = append(head.Env, index)
	headPaths, ok := readPlanGitPaths(head)
	return ok && check(headPaths)
}

func readPlanGitPaths(cmd *exec.Cmd) ([]string, bool) {
	pipe, err := cmd.StdoutPipe()
	if err != nil || cmd.Start() != nil {
		return nil, false
	}
	out, readErr := io.ReadAll(io.LimitReader(pipe, 2<<20))
	_ = pipe.Close()
	err = cmd.Wait()
	if err != nil || readErr != nil || len(out) == 2<<20 {
		return nil, false
	}
	if len(out) == 0 {
		return nil, true
	}
	if out[len(out)-1] != 0 {
		return nil, false
	}
	paths := strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
	for _, path := range paths {
		if path == "." || !filepath.IsLocal(path) || filepath.Clean(path) != path {
			return nil, false
		}
	}
	return paths, true
}
