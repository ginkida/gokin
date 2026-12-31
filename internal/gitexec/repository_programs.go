package gitexec

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// withoutDiffPrograms adds the flags that stop Git from running
// diff.external, diff.<driver>.command and diff.<driver>.textconv, all of which
// a repository's own .git/config can point at any program. --submodule=short
// keeps diff.submodule=diff from starting a second diff inside a submodule,
// which would not see these flags. They go right after the subcommand, ahead of
// revisions and "--".
func withoutDiffPrograms(args []string) []string {
	index := subcommandIndex(args)
	if index < 0 {
		return args
	}
	switch args[index] {
	case "diff":
		return insertAfter(args, index, "--no-ext-diff", "--no-textconv", "--submodule=short")
	case "log", "show":
		// log.showSignature, or %G? in format.pretty, would run gpg.program. A
		// format given by the caller comes later and wins.
		return insertAfter(args, index, "--no-ext-diff", "--no-textconv", "--submodule=short",
			"--no-show-signature", "--pretty=medium")
	case "diff-tree", "diff-index", "diff-files":
		return insertAfter(args, index, "--no-ext-diff", "--no-textconv")
	case "blame", "annotate":
		return insertAfter(args, index, "--no-textconv")
	}
	return args
}

func insertAfter(args []string, index int, flags ...string) []string {
	return slices.Concat(args[:index+1], flags, args[index+1:])
}

func subcommandIndex(args []string) int {
	for i := 0; i < len(args); i++ {
		switch arg := args[i]; {
		case arg == "-C" || arg == "-c" || arg == "--git-dir" || arg == "--work-tree" || arg == "--namespace" || arg == "--config-env":
			i++
		case !strings.HasPrefix(arg, "-"):
			return i
		}
	}
	return -1
}

// convertsContent lists the subcommands that pass file contents through
// filter.<driver> programs, or start one that does.
func convertsContent(subcommand string) bool {
	switch subcommand {
	case "status", "diff", "diff-index", "diff-files", "blame", "annotate",
		"ls-files", "add", "apply", "worktree":
		return true
	}
	return false
}

// SecureUnattended prepares a Git command that runs without asking the user, so
// that nothing named by the repository's own configuration is started:
//
//   - filter.<driver>.clean, smudge and process. Reading a work tree is enough to
//     run one: status, diff and blame all clean modified files. Drivers from the
//     user's own configuration (git-lfs, for example) keep their commands.
//   - programs of a nested repository. Status and diff would start a second Git
//     inside each submodule, under that repository's configuration. They report
//     a submodule at another commit, but not edits inside it: DirtySubmodules
//     finds those.
//   - remote helpers and core.sshCommand, through a lazy fetch in a partial clone,
//     and lfs.customtransfer programs, through a download by git-lfs. Objects that
//     are not stored locally stay missing, or stay LFS pointers.
//
// Call it after cmd.Dir and cmd.Env are set. Commands the user approves, such as
// git add, keep the repository's filters.
func SecureUnattended(ctx context.Context, cmd *exec.Cmd) error {
	if err := SecureSandboxed(ctx, cmd, nil); err != nil {
		return err
	}
	cmd.Env = append(cmd.Environ(), "GIT_NO_LAZY_FETCH=1", "GIT_LFS_SKIP_SMUDGE=1")
	return nil
}

// SecureSandboxed is SecureUnattended for a cmd that then runs under a sandbox
// policy, which also chooses its environment. prepare applies the same policy to
// the configuration query, which runs first; cmd must not be wrapped yet.
func SecureSandboxed(ctx context.Context, cmd *exec.Cmd, prepare func(*exec.Cmd) (func(), error)) error {
	if len(cmd.Args) == 0 {
		return nil
	}
	args := cmd.Args[1:]
	index := subcommandIndex(args)
	if index < 0 || !convertsContent(args[index]) {
		return nil
	}
	cache, _ := ctx.Value(filterCacheKey{}).(*sync.Map)
	key := strings.Join(append([]string{cmd.Dir}, args[:index]...), "\x00")
	var options []string
	cached, ok := any(nil), false
	if cache != nil {
		cached, ok = cache.Load(key)
	}
	if ok {
		options = cached.([]string)
	} else {
		var err error
		options, err = filterOverrides(func(query ...string) ([]byte, error) {
			return runConfigQuery(ctx, cmd, args[:index], query, prepare)
		})
		if err != nil {
			return err
		}
		if cache != nil {
			cache.Store(key, options)
		}
	}
	if args[index] == "status" || args[index] == "diff" {
		args = insertAfter(args, index, "--ignore-submodules=dirty")
	}
	cmd.Args = slices.Concat(cmd.Args[:1], options, args)
	return nil
}

func runConfigQuery(ctx context.Context, cmd *exec.Cmd, global, query []string, prepare func(*exec.Cmd) (func(), error)) ([]byte, error) {
	config := exec.CommandContext(ctx, cmd.Path, slices.Concat(global, []string{"config"}, query)...)
	config.Dir, config.Env, config.Err = cmd.Dir, cmd.Env, cmd.Err
	KillProcessGroupOnCancel(config)
	config.WaitDelay = 100 * time.Millisecond
	if prepare != nil {
		cleanup, err := prepare(config)
		if err != nil {
			return nil, err
		}
		defer cleanup()
	}
	return config.Output()
}

// lfs.extension.<name>.clean and smudge are programs that git-lfs runs itself.
const filterKeys = `^(filter|lfs\.extension)\.`

// repositoryLFS lists the driver that `git lfs install --local` writes. It runs
// the git-lfs the user installed, so it counts as the user's own.
var repositoryLFS = map[string][]string{
	"filter.lfs.clean":    {"git-lfs clean -- %f"},
	"filter.lfs.smudge":   {"git-lfs smudge -- %f", "git-lfs smudge --skip -- %f"},
	"filter.lfs.process":  {"git-lfs filter-process", "git-lfs filter-process --skip"},
	"filter.lfs.required": {"true"},
}

// filterOverrides returns -c options that put every filter key set outside the
// user's configuration back to the user's value, or to none.
func filterOverrides(query func(...string) ([]byte, error)) ([]string, error) {
	output, err := configOutput(query("--show-scope", "-z", "--get-regexp", filterKeys))
	if exit := (*exec.ExitError)(nil); errors.As(err, &exit) && exit.ExitCode() == 129 {
		return filterOverridesWithoutScopes(query) // Git before 2.26
	}
	if err != nil {
		return nil, err
	}
	// Records are the scope, a NUL, then "key\nvalue" and another NUL.
	fields := splitRecords(output)
	if len(fields)%2 != 0 {
		return nil, errors.New("inspect Git filters: unexpected output")
	}
	owned := make(map[string]string)
	var foreign []string
	for i := 0; i < len(fields); i += 2 {
		key, value, _ := strings.Cut(fields[i+1], "\n")
		switch fields[i] {
		case "global", "system", "command":
			owned[key] = value
		default:
			if slices.Contains(repositoryLFS[key], value) {
				owned[key] = value
			}
			foreign = append(foreign, key)
		}
	}
	return overrideKeys(foreign, owned)
}

// filterOverridesWithoutScopes asks for the user's files separately and treats
// every key as repository-owned; restoring a user's own value changes nothing.
func filterOverridesWithoutScopes(query func(...string) ([]byte, error)) ([]string, error) {
	owned := make(map[string]string)
	var all []string
	for _, source := range []string{"--system", "--global", ""} {
		args := []string{"--includes", "-z", "--get-regexp", filterKeys}
		if source != "" {
			args = append([]string{source}, args...)
		}
		output, err := query(args...)
		exit := (*exec.ExitError)(nil)
		if errors.As(err, &exit) && (exit.ExitCode() == 1 || source != "") {
			continue // no match, or the user has no such file
		}
		if err != nil {
			return nil, fmt.Errorf("inspect Git filters: %w", err)
		}
		for _, record := range splitRecords(output) {
			key, value, _ := strings.Cut(record, "\n")
			if source != "" || slices.Contains(repositoryLFS[key], value) {
				owned[key] = value
			}
			if source == "" {
				all = append(all, key)
			}
		}
	}
	return overrideKeys(all, owned)
}

func configOutput(output []byte, err error) ([]byte, error) {
	exit := (*exec.ExitError)(nil)
	switch {
	case err == nil:
		return output, nil
	case errors.As(err, &exit) && exit.ExitCode() == 1:
		return nil, nil // no filter is configured anywhere
	}
	return nil, fmt.Errorf("inspect Git filters: %w", err)
}

func splitRecords(output []byte) []string {
	if len(output) == 0 {
		return nil
	}
	return strings.Split(string(bytes.TrimSuffix(output, []byte{0})), "\x00")
}

func overrideKeys(keys []string, owned map[string]string) ([]string, error) {
	// With a repository's extension git-lfs would run that program: leave no
	// driver that starts git-lfs.
	extended := slices.ContainsFunc(keys, func(key string) bool {
		_, own := owned[key]
		return strings.HasPrefix(key, "lfs.extension.") && !own
	})
	if extended {
		for key, value := range owned {
			if strings.Contains(value, "git-lfs") {
				delete(owned, key)
				driver := key[:strings.LastIndexByte(key, '.')]
				delete(owned, driver+".required")
				keys = append(keys, key, driver+".required")
			}
		}
		slices.Sort(keys)
	}
	var options []string
	seen := make(map[string]bool)
	for _, key := range keys {
		if strings.HasPrefix(key, "lfs.") {
			continue
		}
		// A driver may have an empty name: the key is then "filter..clean".
		if seen[key] || strings.Count(key, ".") < 2 {
			continue
		}
		seen[key] = true
		if strings.ContainsAny(key, "=\r\n") {
			return nil, fmt.Errorf("repository defines a Git filter with an unsupported name %q", key)
		}
		value, ok := owned[key]
		if !ok && strings.HasSuffix(key, ".required") {
			value = "false" // the program it requires is gone
		}
		options = append(options, "-c", key+"="+value)
	}
	return options, nil
}

type filterCacheKey struct{}

// WithFilterCache lets the commands of one operation share a single reading of
// the filter configuration per directory. Do not keep the context any longer:
// the configuration can change between operations.
func WithFilterCache(ctx context.Context) context.Context {
	return context.WithValue(ctx, filterCacheKey{}, &sync.Map{})
}

// WorktreeDirty reports whether a checkout has uncommitted or untracked files,
// including inside its submodules.
func WorktreeDirty(ctx context.Context, dir string) (bool, error) {
	return worktreeDirty(ctx, dir, 0)
}

func worktreeDirty(ctx context.Context, dir string, depth int) (bool, error) {
	if depth > 16 {
		return false, errors.New("submodules are nested too deeply")
	}
	status, err := RunWorktreeGit(ctx, dir, "status", "--porcelain=v1", "--untracked-files=all")
	if err != nil || status != "" {
		return status != "", err
	}
	nested, err := dirtySubmodules(ctx, dir, depth)
	return len(nested) > 0, err
}

// DirtySubmodules lists the initialized submodules at or below dir that contain
// uncommitted or untracked files, which SecureUnattended keeps out of status and
// diff. Each repository is asked separately, so that none of them can run a
// program from its configuration.
func DirtySubmodules(ctx context.Context, dir string) ([]string, error) {
	return dirtySubmodules(ctx, dir, 0)
}

func dirtySubmodules(ctx context.Context, dir string, depth int) ([]string, error) {
	index, err := RunWorktreeGit(ctx, dir, "ls-files", "--stage", "-z")
	if err != nil {
		return nil, err
	}
	var dirty []string
	for record := range strings.SplitSeq(index, "\x00") {
		info, path, ok := strings.Cut(record, "\t")
		if !ok || !strings.HasPrefix(info, "160000 ") {
			continue
		}
		nested := filepath.Join(dir, filepath.FromSlash(path))
		if _, err := os.Lstat(filepath.Join(nested, ".git")); os.IsNotExist(err) {
			continue // not initialized: nothing is checked out
		} else if err != nil {
			return dirty, err
		}
		changed, err := worktreeDirty(ctx, nested, depth+1)
		if err != nil {
			return dirty, fmt.Errorf("inspect submodule %s: %w", path, err)
		}
		if changed {
			dirty = append(dirty, path)
		}
	}
	return dirty, nil
}

// SubmoduleNote describes changes inside the submodules at or below scope, a
// path relative to dir ("" or "." for all), for output that would otherwise
// read as "clean". It is empty when there are none.
func SubmoduleNote(ctx context.Context, dir, scope string) string {
	dirty, err := DirtySubmodules(ctx, dir)
	if err != nil {
		return "Changes inside submodules could not be checked: " + err.Error()
	}
	if scope != "" {
		dirty = slices.DeleteFunc(dirty, func(path string) bool {
			rel, err := filepath.Rel(filepath.FromSlash(scope), filepath.FromSlash(path))
			return err != nil || !filepath.IsLocal(rel)
		})
	}
	if len(dirty) == 0 {
		return ""
	}
	return "Uncommitted changes inside submodules (inspect each with git -C <submodule>): " + strings.Join(dirty, ", ")
}
