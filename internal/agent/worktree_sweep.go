package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gokin/internal/gitexec"
	"gokin/internal/securefs"
)

// SweepSubagentWorktrees checks registered explicit subagent checkouts of the
// current repository. It leaves the caller's checkout and unverifiable work in
// place. The caller supplies the retention cutoff and cancellation context.
func SweepSubagentWorktrees(ctx context.Context, workDir string, cutoff time.Time) {
	top, common, err := gitexec.WorktreeRepository(ctx, workDir)
	if err != nil {
		return
	}
	list, err := gitexec.RunWorktreeGit(ctx, top, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return
	}
	for entry := range strings.SplitSeq(list, "\x00") {
		if ctx.Err() != nil {
			return
		}
		path, ok := strings.CutPrefix(entry, "worktree ")
		if !ok || path == top || !isSubagentWorktreePath(path) {
			continue
		}
		sweepSubagentWorktree(ctx, path, common, cutoff)
	}
}

func sweepSubagentWorktree(ctx context.Context, path, common string, cutoff time.Time) {
	parent := filepath.Dir(path)
	owner := filepath.Join(parent, agentWorktreeOwnerFile)
	expired := func() bool {
		info, err := os.Lstat(owner)
		return err == nil && info.Mode().IsRegular() && info.ModTime().Before(cutoff)
	}
	if !expired() {
		return
	}
	if canonical, err := filepath.EvalSymlinks(path); err != nil || canonical != path {
		return
	}
	admin, registered, err := gitexec.LinkedWorktreeDirectories(path)
	if err != nil || registered != common {
		return
	}
	lock, err := newAgentWorktreeLock(path, common)
	if err != nil {
		return
	}
	defer lock.lease.Release()
	if !expired() {
		return
	}
	recorded, err := securefs.ReadPrivateFile(owner, 4096)
	if err != nil || !strings.HasPrefix(string(recorded), agentWorktreeLockPrefix) {
		return
	}
	if err := lock.recoverOwner(ctx, admin); err != nil {
		return
	}
	base, err := securefs.ReadPrivateFile(filepath.Join(parent, agentWorktreeBaseFile), 256)
	if err != nil {
		return
	}
	removal, _ := gitexec.RemoveUnchangedWorktree(ctx, path, common, strings.TrimSuffix(string(base), "\n"), "")
	if removal.Removed {
		_ = lock.removeCheckoutMetadata()
	}
}
