package security

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"gokin/internal/fileutil"
	"gokin/internal/gitexec"
)

// Keep repository state writable, but bind execution-bearing metadata last.
// A self-bind also anchors .git against renames on Linux.
func sandboxGitMounts(root string) (data, protected []sandboxMount, resultErr error) {
	root, err := canonicalSandboxPath(root)
	if err != nil {
		return nil, nil, err
	}
	entry := filepath.Join(root, ".git")
	info, err := os.Lstat(entry)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil, nil
		}
		return nil, nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, nil, fmt.Errorf("%w: Git metadata symlink %s cannot become a sandbox grant", errUnsafeSandboxScope, entry)
	}
	var dirs []string
	if info.IsDir() {
		dir, err := canonicalSandboxPath(entry)
		if err != nil {
			return nil, nil, err
		}
		data = append(data, sandboxMount{dir, true})
		dirs = append(dirs, dir)
	} else {
		paths := worktreeMetadata(root)
		if len(paths) == 0 {
			return nil, []sandboxMount{{entry, false}}, nil
		}
		for i, path := range paths {
			name := filepath.Base(path)
			data = append(data, sandboxMount{path, i == 0 || name == "objects" || name == "refs" || name == "logs"})
		}
		dirs = append(dirs, paths[0], filepath.Dir(filepath.Dir(paths[0])))
		protected = append(protected, sandboxMount{entry, false})
	}
	createGitMetadata(dirs[0], info.IsDir())
	for _, dir := range dirs {
		for _, name := range []string{"config", "config.worktree", "hooks", "info", "gitdir", "commondir"} {
			path := filepath.Join(dir, name)
			if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink != 0 {
				return nil, nil, fmt.Errorf("%w: execution-bearing Git metadata must not be a symlink: %s", errUnsafeSandboxScope, path)
			}
			if resolved, err := canonicalSandboxPath(path); err == nil {
				path = resolved
			}
			protected = append(protected, sandboxMount{path, false})
		}
	}
	return data, protected, nil
}

// createGitMetadata creates the missing files and directories from which Git
// takes programs, because Linux cannot bind a path that does not exist: a command
// could create .git/commondir and give Git a whole configuration of its own. They
// are not removed, for the reason given at createConfigDirectories; the exception
// is a commondir that would hide a setting made later. Errors mean that nobody
// can write here.
func createGitMetadata(dir string, repository bool) {
	if runtime.GOOS != "linux" {
		return
	}
	createEmpty := func(name string) {
		if file, err := os.OpenFile(filepath.Join(dir, name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644); err == nil {
			_ = file.Close()
		}
	}
	createEmpty("config.worktree")
	if !repository { // a linked worktree has a commondir, and hooks and info are there
		return
	}
	createEmpty("config")
	for _, name := range []string{"hooks", "info"} {
		_ = os.Mkdir(filepath.Join(dir, name), 0o755)
	}
	const itself = "./\n" // Git rejects an empty one and libgit2 one with "."
	path := filepath.Join(dir, "commondir")
	if _, err := os.Lstat(path); os.IsNotExist(err) {
		if chosen, known := choosesCheckout(dir); known && !chosen {
			_ = fileutil.AtomicWrite(path, []byte(itself), 0o644) // Git fails on a half-written one
		}
	} else if content, err := fileutil.ReadRegularFile(path, 64); err == nil && string(content) == itself {
		if chosen, known := choosesCheckout(dir); known && chosen {
			_ = os.Remove(path)
		}
	}
}

// choosesCheckout reports whether the configuration in dir sets core.bare or
// core.worktree. Git ignores both once a commondir exists, and would then work on
// another directory.
func choosesCheckout(dir string) (chosen, known bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	get := func(args ...string) (value string, set, known bool) {
		cmd := gitexec.CommandContext(ctx, append([]string{"config", "--file", filepath.Join(dir, "config"), "--no-includes"}, args...)...)
		cmd.Dir = string(filepath.Separator)
		output, err := cmd.Output()
		var exit *exec.ExitError
		unset := errors.As(err, &exit) && exit.ExitCode() == 1
		return strings.TrimSpace(string(output)), !unset, unset || err == nil
	}
	bare, _, known := get("--type=bool", "--get", "core.bare")
	if !known || bare == "true" {
		return bare == "true", known
	}
	_, chosen, known = get("--get", "core.worktree")
	return chosen, known
}
