package tools

import (
	"context"
	"fmt"
	"os/exec"

	"gokin/internal/gitexec"
)

// newProcessGroupCommand creates a context-bound command whose cancellation
// reaches descendants as well as the immediate process. Git and GH routinely
// spawn hooks, credential helpers, SSH, pagers, and external diff/merge
// drivers; leader-only cancellation can otherwise leave those processes alive
// after the user presses Esc or a tool deadline expires.
func newProcessGroupCommand(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	if name == "git" {
		cmd = gitexec.CommandContext(ctx, args...)
	}
	KillProcessGroupOnCancel(cmd)
	return cmd
}

// approvedGitCommand is for Git commands that the user approved and that may run
// hooks: the user's own ones run, those from the repository's configuration do not.
func approvedGitCommand(ctx context.Context, dir string, args ...string) (*exec.Cmd, error) {
	cmd := newProcessGroupCommand(ctx, "git", args...)
	cmd.Dir = dir
	if err := gitexec.SecureHooks(ctx, cmd); err != nil {
		return nil, fmt.Errorf("inspect the repository's Git hooks: %w", err)
	}
	return cmd, nil
}
