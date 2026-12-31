package gitexec

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

func WorktreeRepository(ctx context.Context, cwd string) (top, common string, err error) {
	top, err = RunWorktreeGit(ctx, cwd, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", "", err
	}
	top, err = filepath.EvalSymlinks(top)
	if err != nil {
		return "", "", err
	}
	common = filepath.Join(top, ".git")
	metadata, err := os.Lstat(common)
	if err != nil {
		return "", "", err
	}
	if !metadata.IsDir() {
		_, common, err = LinkedWorktreeDirectories(top)
	}
	return top, common, err
}

func CheckoutWorktree(ctx context.Context, path, expectedCommon string) error {
	admin, common, err := LinkedWorktreeDirectories(path)
	if err != nil {
		return err
	}
	if common != expectedCommon {
		return fmt.Errorf("registered worktree repository changed")
	}
	index := filepath.Join(admin, "index")
	if _, err := os.Lstat(index); !os.IsNotExist(err) {
		return fmt.Errorf("worktree index appeared before initial checkout")
	}
	objectFormat, err := RunWorktreeGit(ctx, path, "rev-parse", "--show-object-format")
	if err != nil {
		return err
	}
	// Populate the index and checkout using isolated repository metadata. This
	// avoids running checkout hooks or configured smudge/process filters.
	projection, cleanup, err := PlanRepository(path)
	if err != nil {
		return err
	}
	defer cleanup()
	switch objectFormat {
	case "sha1":
	case "sha256":
		contents := []byte("[core]\n\trepositoryformatversion = 1\n[extensions]\n\tobjectformat = sha256\n")
		if err := os.WriteFile(filepath.Join(projection, "config"), contents, 0600); err != nil {
			return err
		}
	default:
		return fmt.Errorf("unsupported Git object format %q", objectFormat)
	}
	cmd := CommandContext(ctx, "--no-pager", "--git-dir="+projection, "--work-tree="+path, "read-tree", "-m", "-u", "HEAD")
	cmd.Dir = path
	cmd.Env = append(PlanEnvironment(), "GIT_INDEX_FILE="+index)
	_, err = worktreeGitOutput(cmd)
	return err
}

func RunWorktreeGit(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := CommandContext(ctx, args...)
	cmd.Dir = dir
	cmd.Env = PlanEnvironment()
	if err := SecureUnattended(ctx, cmd); err != nil {
		return "", err
	}
	return worktreeGitOutput(cmd)
}

func worktreeGitOutput(cmd *exec.Cmd) (string, error) {
	KillProcessGroupOnCancel(cmd)
	output, err := cmd.Output()
	if failure, ok := err.(*exec.ExitError); ok {
		return "", fmt.Errorf("git worktree operation: %w: %s", err, strings.TrimSpace(string(failure.Stderr)))
	}
	return strings.TrimRight(string(output), "\r\n"), err
}
