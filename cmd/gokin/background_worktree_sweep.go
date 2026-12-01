package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	backgroundstore "gokin/internal/background"
	"gokin/internal/claudesources"
	"gokin/internal/fileutil"
	"gokin/internal/gitexec"
	"gokin/internal/securefs"
)

const backgroundWorktreeRecord = "gokin-background-worktree"
const backgroundWorktreeIDFile = "gokin-background-worktree-id"

func recordBackgroundWorktree(ctx context.Context, path, branch string) error {
	admin, _, err := gitexec.LinkedWorktreeDirectories(path)
	if err != nil {
		return err
	}
	commit, err := gitexec.RunWorktreeGit(ctx, path, "rev-parse", "--verify", "HEAD")
	if err != nil {
		return err
	}
	if ensureWorktreeIdentifier(ctx, admin, backgroundWorktreeIDFile) == "" {
		return fmt.Errorf("could not record background checkout identity")
	}
	return fileutil.AtomicWriteString(filepath.Join(admin, backgroundWorktreeRecord), branch+"\n"+commit+"\n", 0600)
}

func refreshBackgroundWorktreeRecord(admin string) error {
	marker := filepath.Join(admin, backgroundWorktreeRecord)
	data, err := securefs.ReadPrivateFile(marker, 512)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return fileutil.AtomicWrite(marker, data, 0600)
}

func reserveBackgroundWorktree(job *backgroundstore.Job) error {
	admin, _, err := gitexec.LinkedWorktreeDirectories(job.WorkDir)
	if err != nil {
		return err
	}
	lease, err := backgroundstore.AcquireWorktreeLease(admin)
	if err != nil {
		return err
	}
	defer lease.Release()
	id := readWorktreeIdentifier(admin, backgroundWorktreeIDFile)
	if job.ManagedWorktreeID != "" && id != job.ManagedWorktreeID {
		return fmt.Errorf("managed background worktree identity changed")
	}
	job.ManagedWorktreeID = id
	return refreshBackgroundWorktreeRecord(admin)
}

func preserveForegroundWorktree(cwd string) error {
	roots := claudesources.RepositoryRoots(cwd)
	if len(roots) == 0 {
		return nil
	}
	path := roots[len(roots)-1]
	admin, common, err := gitexec.LinkedWorktreeDirectories(path)
	if err != nil || filepath.Dir(path) != managedWorktreeDir(common) {
		return nil
	}
	marker := filepath.Join(admin, backgroundWorktreeRecord)
	if _, err := os.Lstat(marker); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	lease, err := backgroundstore.AcquireWorktreeLease(admin)
	if err != nil {
		return fmt.Errorf("open background worktree in foreground: %w", err)
	}
	defer lease.Release()
	if err := verifyManagedWorktree(path, common); err != nil {
		return err
	}
	if err := os.Remove(marker); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func sweepBackgroundWorktrees(ctx context.Context, cwd string, cutoff time.Time) {
	top, common, err := gitexec.WorktreeRepository(ctx, cwd)
	if err != nil {
		return
	}
	entries, err := gitexec.RunWorktreeGit(ctx, top, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return
	}
	for entry := range strings.SplitSeq(entries, "\x00") {
		if ctx.Err() != nil {
			return
		}
		path, ok := strings.CutPrefix(entry, "worktree ")
		if ok && path != top && filepath.Dir(path) == managedWorktreeDir(common) {
			sweepBackgroundWorktree(ctx, path, common, cutoff)
		}
	}
}

func sweepBackgroundWorktree(ctx context.Context, path, common string, cutoff time.Time) {
	admin, registered, err := gitexec.LinkedWorktreeDirectories(path)
	if err != nil || registered != common {
		return
	}
	marker := filepath.Join(admin, backgroundWorktreeRecord)
	expired := func() bool {
		info, err := os.Lstat(marker)
		return err == nil && info.Mode().IsRegular() && info.ModTime().Before(cutoff)
	}
	if !expired() {
		return
	}
	lease, err := backgroundstore.AcquireWorktreeLease(admin)
	if err != nil {
		return
	}
	defer lease.Release()
	if !expired() {
		return
	}
	record, err := securefs.ReadPrivateFile(marker, 512)
	branch, base, ok := strings.Cut(strings.TrimSuffix(string(record), "\n"), "\n")
	if err != nil || !ok || branch != "worktree-"+filepath.Base(path) || base == "" {
		return
	}
	if _, err := os.Lstat(filepath.Join(admin, "locked")); err == nil {
		reason, err := readBackgroundGitLock(admin)
		if err != nil || !strings.HasPrefix(reason, backgroundGitLockPrefix) {
			return
		}
		if err := recoverBackgroundGitLock(ctx, nil, admin, common, path); err != nil {
			return
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return
	}
	_, _ = gitexec.RemoveUnchangedWorktree(ctx, path, common, base, branch)
}
