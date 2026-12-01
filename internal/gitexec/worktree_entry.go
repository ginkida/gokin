package gitexec

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// RegisteredWorktree describes a linked checkout whose Git markers point
// back to it and whose checkout index is present.
type RegisteredWorktree struct {
	Path      string
	AdminDir  string
	CommonDir string
}

func RegisteredWorktreeAt(path string) (RegisteredWorktree, error) {
	admin, common, err := LinkedWorktreeDirectories(path)
	if err != nil {
		return RegisteredWorktree{}, err
	}
	index, err := os.Lstat(filepath.Join(admin, "index"))
	if err != nil || !index.Mode().IsRegular() {
		return RegisteredWorktree{}, fmt.Errorf("registered checkout at %s has no usable Git index", path)
	}
	return RegisteredWorktree{Path: path, AdminDir: admin, CommonDir: common}, nil
}

// ResolveWorktreeEntry validates an existing checkout before a session can
// move into it. The current linked checkout limits further switches to the
// managed worktrees of its own repository.
func ResolveWorktreeEntry(ctx context.Context, launchDir, activeDir, requested string) (RegisteredWorktree, error) {
	if requested == "" || strings.ContainsAny(requested, "\r\n\x00") {
		return RegisteredWorktree{}, fmt.Errorf("a worktree path is required")
	}
	cwd := launchDir
	if activeDir != "" {
		cwd = activeDir
	}
	cwd, err := filepath.EvalSymlinks(cwd)
	if err != nil {
		return RegisteredWorktree{}, err
	}
	path := filepath.Clean(requested)
	if !filepath.IsAbs(path) {
		path = filepath.Join(cwd, path)
	}
	target, err := RegisteredWorktreeAt(path)
	if err != nil {
		return RegisteredWorktree{}, fmt.Errorf("invalid registered worktree %s: %w", path, err)
	}
	top, common, err := WorktreeRepository(ctx, path)
	if err != nil || top != path || common != target.CommonDir {
		return RegisteredWorktree{}, fmt.Errorf("Git does not recognize %s as the registered checkout root", path)
	}
	if activeDir != "" {
		active, err := RegisteredWorktreeAt(cwd)
		if err != nil {
			return RegisteredWorktree{}, fmt.Errorf("could not verify the active checkout: %w", err)
		}
		managed := filepath.Join(filepath.Dir(active.CommonDir), ".claude", "worktrees")
		if target.CommonDir != active.CommonDir || !withinWorktreeDirectory(managed, path) {
			return RegisteredWorktree{}, fmt.Errorf("switching from an active worktree is limited to managed checkouts under %s", managed)
		}
		return target, nil
	}
	_, launcherCommon, err := WorktreeRepository(ctx, cwd)
	if err != nil {
		return RegisteredWorktree{}, fmt.Errorf("could not verify the launch repository: %w", err)
	}
	if launcherCommon != target.CommonDir {
		return RegisteredWorktree{}, fmt.Errorf("worktree %s belongs to another repository", path)
	}
	return target, nil
}

func withinWorktreeDirectory(parent, child string) bool {
	relative, err := filepath.Rel(parent, child)
	return err == nil && relative != "." && filepath.IsLocal(relative)
}
