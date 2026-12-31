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
//   - transports, askpass and credential programs, through a lazy fetch in a
//     partial clone or a download by git-lfs. Objects that are not stored locally
//     stay missing, or stay LFS pointers.
//
// Call it after cmd.Dir and cmd.Env are set. Commands the user approves, such as
// git add, keep the repository's filters.
func SecureUnattended(ctx context.Context, cmd *exec.Cmd) error {
	if err := SecureSandboxed(ctx, cmd, nil); err != nil {
		return err
	}
	// GIT_LFS_SKIP_SMUDGE would leave pointers in place of cached files as well.
	cmd.Env = append(cmd.Environ(), "GIT_NO_LAZY_FETCH=1", "GIT_LFS_SKIP_DOWNLOAD_ERRORS=1",
		"GIT_SSH_COMMAND=false", "GIT_ASKPASS=", "GIT_TERMINAL_PROMPT=0")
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
	if index < 0 {
		return nil
	}
	keys := filterKeys
	if args[index] == "apply" && slices.ContainsFunc(args[index+1:], func(arg string) bool { return arg == "--3way" || arg == "-3" }) {
		keys = applyKeys
	}
	if !convertsContent(args[index]) {
		if !changesRepository(args[index]) {
			return nil
		}
		keys = hookKeys
	}
	cache, _ := ctx.Value(filterCacheKey{}).(*sync.Map)
	key := strings.Join(append([]string{keys, cmd.Dir}, args[:index]...), "\x00")
	var options []string
	cached, ok := any(nil), false
	if cache != nil {
		cached, ok = cache.Load(key)
	}
	if ok {
		options = cached.([]string)
	} else {
		var err error
		options, err = filterOverrides(keys, func(query ...string) ([]byte, error) {
			return runConfigQuery(ctx, cmd, args[:index], query, prepare)
		})
		if err != nil {
			return err
		}
		if cache != nil {
			cache.Store(key, options)
		}
	}
	switch args[index] {
	case "status", "diff":
		args = insertAfter(args, index, "--ignore-submodules=dirty")
	case "apply", "worktree": // these write files, so git-lfs may want to download
		options = append(slices.Clone(options), "-c", "lfs.url=file://"+os.DevNull, "-c", "credential.helper=")
	}
	cmd.Args = slices.Concat(cmd.Args[:1], options, args)
	return nil
}

// SecureHooks prepares a Git command that the user approved and that may run
// hooks. Hooks defined in the repository's own configuration are switched off by
// name; those in the user's configuration run, as they do outside gokin. Files in
// the hooks directory are a separate matter, see Hooks.
func SecureHooks(ctx context.Context, cmd *exec.Cmd) error {
	if len(cmd.Args) == 0 {
		return nil
	}
	args := cmd.Args[1:]
	index := subcommandIndex(args)
	if index < 0 {
		return nil
	}
	options, err := filterOverrides(hookKeys, func(query ...string) ([]byte, error) {
		return runConfigQuery(ctx, cmd, args[:index], query, nil)
	})
	if err != nil {
		return err
	}
	for i := 0; i < len(args); i++ {
		if i+1 < index && args[i] == "-c" && slices.Contains(eventSwitches, args[i+1]) {
			i++
			continue
		}
		if i == index {
			options = append(options, args[i:]...)
			break
		}
		options = append(options, args[i])
	}
	cmd.Args = append(cmd.Args[:1:1], options...)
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

// Besides filters: programs that git-lfs starts itself, for its extensions and
// for transfers; and hooks, for Git versions that can switch them off only by
// name. Git prints section and variable names in lower case.
const filterKeys = `^(filter\.|hook\.|lfs\.extension\.|lfs\.customtransfer\.|lfs\.(.*\.)?standalonetransferagent$)`

// applyKeys adds the merge drivers, which "git apply --3way" starts.
const applyKeys = filterKeys + `|^merge\..*\.driver$`

// hookKeys is for commands that run no filters.
const hookKeys = `^hook\.`

// changesRepository lists the other subcommands gokin uses that may run hooks.
func changesRepository(subcommand string) bool {
	switch subcommand {
	case "commit", "branch", "checkout", "switch", "merge", "push", "fetch", "tag", "update-ref", "symbolic-ref", "read-tree", "reset":
		return true
	}
	return false
}

// repositoryLFS lists the driver that `git lfs install --local` writes. It runs
// the git-lfs the user installed, so it counts as the user's own.
var repositoryLFS = map[string][]string{
	"filter.lfs.clean":    {"git-lfs clean -- %f", "git-lfs clean %f"},
	"filter.lfs.smudge":   {"git-lfs smudge -- %f", "git-lfs smudge --skip -- %f", "git-lfs smudge %f", "git-lfs smudge --skip %f"},
	"filter.lfs.process":  {"git-lfs filter-process", "git-lfs filter-process --skip"},
	"filter.lfs.required": {"true"},
}

// filterOverrides returns -c options that put every filter key set outside the
// user's configuration back to the user's value, or to none.
func filterOverrides(keys string, query func(...string) ([]byte, error)) ([]string, error) {
	output, err := configOutput(query("--show-scope", "-z", "--get-regexp", keys))
	if exit := (*exec.ExitError)(nil); errors.As(err, &exit) && exit.ExitCode() == 129 {
		return filterOverridesWithoutScopes(keys, query) // Git before 2.26
	}
	if err != nil {
		return nil, err
	}
	// Records are the scope, a NUL, then "key\nvalue" and another NUL.
	fields := splitRecords(output)
	if len(fields)%2 != 0 {
		return nil, errors.New("read Git configuration: unexpected output")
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
func filterOverridesWithoutScopes(keys string, query func(...string) ([]byte, error)) ([]string, error) {
	owned := make(map[string]string)
	var all []string
	for _, source := range []string{"--system", "--global", ""} {
		args := []string{"--includes", "-z", "--get-regexp", keys}
		if source != "" {
			args = append([]string{source}, args...)
		}
		output, err := query(args...)
		exit := (*exec.ExitError)(nil)
		if errors.As(err, &exit) && (exit.ExitCode() == 1 || source != "") {
			continue // no match, or the user has no such file
		}
		if err != nil {
			return nil, configError(err)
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
	return nil, configError(err)
}

func configError(err error) error {
	if exit := (*exec.ExitError)(nil); errors.As(err, &exit) && len(exit.Stderr) > 0 {
		return fmt.Errorf("read Git configuration: %w: %s", err, bytes.TrimSpace(exit.Stderr))
	}
	return fmt.Errorf("read Git configuration: %w", err)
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
		return strings.HasPrefix(key, "lfs.extension.") && !strings.HasSuffix(key, ".priority") && !own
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
		if strings.HasPrefix(key, "lfs.extension.") {
			continue
		}
		// A driver may have an empty name: the key is then "filter..clean".
		if seen[key] || strings.Count(key, ".") < 2 {
			continue
		}
		seen[key] = true
		if strings.ContainsAny(key, "=\r\n") {
			return nil, fmt.Errorf("repository defines a Git filter, hook or merge driver with an unsupported name %q", key)
		}
		if strings.HasPrefix(key, "hook.") {
			// Without a command of its own the repository only adjusts a hook of
			// the user's, which stays.
			if name, command := strings.CutSuffix(key, ".command"); command {
				options = append(options, "-c", name+".enabled=false")
			}
			continue
		}
		value, ok := owned[key]
		if !ok && strings.HasPrefix(key, "merge.") {
			value = "git merge-file --marker-size=%L %A %O %B" // an empty driver fails
		}
		if driver, required := strings.CutSuffix(key, ".required"); required && strings.HasPrefix(key, "filter.") {
			_, clean := owned[driver+".clean"]
			_, process := owned[driver+".process"]
			if !ok || !clean && !process {
				value = "false" // the program it requires is gone
			}
		}
		options = append(options, "-c", key+"="+value)
		// An empty process still keeps Git from using the user's own clean and
		// smudge. Unfiltered content is better than a failing command.
		if driver, process := strings.CutSuffix(key, ".process"); process && !ok && strings.HasPrefix(key, "filter.") {
			options = append(options, "-c", driver+".required=false")
			seen[driver+".required"] = true
		}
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
	status, err := inspectionGit(ctx, dir, depth, "status", "--porcelain=v1", "--untracked-files=all")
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

// inspectionGit reads a checkout the way it was written: gokin creates its own
// worktrees without the user's configuration, but submodules inside them are
// checked out by ordinary Git, with the user's filters.
func inspectionGit(ctx context.Context, dir string, depth int, args ...string) (string, error) {
	if depth == 0 {
		return RunWorktreeGit(ctx, dir, args...)
	}
	cmd := CommandContext(ctx, args...)
	cmd.Dir = dir
	// GIT_DIR and the like would name the outer repository instead of this one.
	cmd.Env = append(WithoutRepositoryVariables(os.Environ()), "LC_ALL=C", "GIT_OPTIONAL_LOCKS=0")
	if err := SecureUnattended(ctx, cmd); err != nil {
		return "", err
	}
	return worktreeGitOutput(cmd)
}

// WithoutRepositoryVariables drops the variables that choose a repository, so that
// a command works on the one in its directory.
func WithoutRepositoryVariables(env []string) []string {
	return slices.DeleteFunc(env, func(entry string) bool {
		name, _, _ := strings.Cut(entry, "=")
		switch strings.ToUpper(name) { // Windows ignores the case
		case "GIT_DIR", "GIT_WORK_TREE", "GIT_COMMON_DIR", "GIT_INDEX_FILE", "GIT_PREFIX", "GIT_NAMESPACE",
			"GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_SHALLOW_FILE", "GIT_GRAFT_FILE":
			return true
		}
		return false
	})
}

func dirtySubmodules(ctx context.Context, dir string, depth int) ([]string, error) {
	index, err := inspectionGit(ctx, dir, depth, "ls-files", "--stage", "-z")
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
			// Not initialized. Files written there belong to no repository.
			entries, err := os.ReadDir(nested)
			if err != nil && !os.IsNotExist(err) {
				return dirty, err
			}
			if len(entries) > 0 {
				dirty = append(dirty, path)
			}
			continue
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

// SubmoduleNote describes changes inside submodules for output that would
// otherwise read as "clean". It is empty when there are none. path, relative to
// dir, limits it to one file or directory; without one it covers the repository.
func SubmoduleNote(ctx context.Context, dir, path string) string {
	root := dir
	if path == "" { // like status, look beyond a subdirectory
		if top, err := inspectionGit(ctx, dir, 0, "rev-parse", "--show-toplevel"); err == nil {
			root = filepath.FromSlash(strings.TrimRight(top, "\r\n"))
		}
	}
	dirty, err := DirtySubmodules(ctx, root)
	if err != nil {
		return "Changes inside submodules could not be checked: " + err.Error()
	}
	if path = filepath.ToSlash(filepath.Clean(path)); path != "." {
		dirty = slices.DeleteFunc(dirty, func(module string) bool {
			return module != path && !strings.HasPrefix(module, path+"/") && !strings.HasPrefix(path, module+"/")
		})
	}
	if len(dirty) == 0 {
		return ""
	}
	if base, err := filepath.EvalSymlinks(dir); err == nil && root != dir {
		for i, module := range dirty {
			if rel, err := filepath.Rel(base, filepath.Join(root, filepath.FromSlash(module))); err == nil {
				dirty[i] = filepath.ToSlash(rel)
			}
		}
	}
	return "Uncommitted changes inside submodules (inspect each with git -C <submodule>): " + strings.Join(dirty, ", ")
}
