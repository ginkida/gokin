package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/google/uuid"

	backgroundstore "gokin/internal/background"
	"gokin/internal/fileutil"
	"gokin/internal/gitexec"
	"gokin/internal/securefs"
)

const backgroundGitLockPrefix = "gokin-background "
const backgroundGitLockOwner = "gokin-background-lock-owner"

func reserveBackgroundJobWorktree(store *backgroundstore.Store, cwd string, job *backgroundstore.Job) error {
	if job.HookWorktree == nil {
		if job.LaunchDir == "" {
			return nil
		}
		return reserveBackgroundWorktree(job)
	}
	binding := backgroundWorkerContext{workDir: job.WorkDir, launchDir: job.LaunchDir, hookWorktree: job.HookWorktree}
	if _, err := binding.resolveWorkDir(context.Background(), cwd); err != nil {
		return err
	}
	lease, _, _, err := acquireHookBackgroundLease(store, job.WorkDir)
	if err != nil {
		return err
	}
	return lease.Release()
}

func acquireHookBackgroundLease(store *backgroundstore.Store, path string) (*backgroundstore.WorkerLease, string, string, error) {
	admin, common, err := gitexec.LinkedWorktreeDirectories(path)
	if err == nil {
		lease, err := backgroundstore.AcquireWorktreeLease(admin)
		return lease, admin, common, err
	}
	lease, err := store.AcquireHookWorktreeLease(path)
	return lease, "", "", err
}

func (w *backgroundWorkerContext) claimWorktree(cwd string) (claimErr error) {
	ctx, cancel := worktreeGitContext(context.Background())
	defer cancel()
	path, err := w.resolveWorkDir(ctx, cwd)
	if err != nil {
		return err
	}
	var lease *backgroundstore.WorkerLease
	var admin, common string
	if w.hookWorktree != nil {
		lease, admin, common, err = acquireHookBackgroundLease(w.store, path)
	} else {
		admin, common, err = gitexec.LinkedWorktreeDirectories(path)
		if err != nil {
			return err
		}
		_, launchCommon, repoErr := gitexec.WorktreeRepository(ctx, w.launchDir)
		if repoErr != nil || common != launchCommon {
			return fmt.Errorf("background checkout registration changed")
		}
		lease, err = backgroundstore.AcquireWorktreeLease(admin)
	}
	if err != nil {
		return fmt.Errorf("claim background checkout lease: %w", err)
	}
	defer func() {
		if claimErr != nil {
			_ = lease.Release()
		}
	}()
	if w.hookWorktree != nil && !w.hookWorktree.MatchesCheckout(path) {
		return fmt.Errorf("hook-created background worktree changed while claiming its lease")
	}
	if w.managedWorktreeID != "" && readWorktreeIdentifier(admin, backgroundWorktreeIDFile) != w.managedWorktreeID {
		return fmt.Errorf("managed background worktree changed while claiming its lease")
	}
	if admin == "" {
		w.worktreeLease = lease
		return nil
	}
	if _, err := readBackgroundGitLock(admin); !errors.Is(err, os.ErrNotExist) {
		if err := recoverBackgroundGitLock(ctx, w.store, admin, common, path); err != nil {
			return fmt.Errorf("lock background checkout: %w", err)
		}
	}
	reason := fmt.Sprintf("%s%s %d %s", backgroundGitLockPrefix, w.id, os.Getpid(), uuid.NewString())
	if err := fileutil.AtomicWriteString(filepath.Join(admin, backgroundGitLockOwner), reason+"\n", 0600); err != nil {
		return err
	}
	if _, err := gitexec.RunWorktreeGit(ctx, path, "worktree", "lock", "--reason", reason, "--", path); err != nil {
		return fmt.Errorf("lock background checkout: %w", err)
	}
	w.unlockWorktree = func() error {
		ctx, cancel := worktreeGitContext(context.Background())
		defer cancel()
		return unlockBackgroundGitWorktree(ctx, admin, common, path, reason)
	}
	if w.hookWorktree == nil {
		if err := refreshBackgroundWorktreeRecord(admin); err != nil {
			fmt.Fprintf(os.Stderr, "Warning: failed to refresh background worktree retention: %v\n", err)
		}
	}
	w.worktreeLease = lease
	return nil
}

func readBackgroundGitLock(admin string) (string, error) {
	data, err := securefs.ReadRegularFile(filepath.Join(admin, "locked"), 4096)
	return strings.TrimSuffix(string(data), "\n"), err
}

func unlockBackgroundGitWorktree(ctx context.Context, admin, common, path, reason string) error {
	currentAdmin, currentCommon, err := gitexec.LinkedWorktreeDirectories(path)
	if err != nil || currentAdmin != admin || currentCommon != common {
		return fmt.Errorf("background checkout registration changed")
	}
	current, err := readBackgroundGitLock(admin)
	if err != nil || current != reason {
		return fmt.Errorf("background checkout lock ownership changed")
	}
	_, err = gitexec.RunWorktreeGit(ctx, path, "worktree", "unlock", "--", path)
	return err
}

func recoverBackgroundGitLock(ctx context.Context, store *backgroundstore.Store, admin, common, path string) error {
	existing, readErr := readBackgroundGitLock(admin)
	owner, prefixed := strings.CutPrefix(existing, backgroundGitLockPrefix)
	if readErr != nil || !prefixed {
		return fmt.Errorf("background checkout has a manual or unverifiable Git lock")
	}
	record, err := securefs.ReadPrivateFile(filepath.Join(admin, backgroundGitLockOwner), 4096)
	if err == nil && string(record) == existing+"\n" {
		// The caller holds the checkout lease, which is acquired before a
		// managed worker records and takes its native lock.
		return unlockBackgroundGitWorktree(ctx, admin, common, path, existing)
	}
	id, pidText, split := strings.Cut(owner, " ")
	pid, pidErr := strconv.Atoi(pidText)
	if _, idErr := uuid.Parse(id); !split || idErr != nil || pidErr != nil || pid <= 0 {
		return fmt.Errorf("background checkout has a manual or unverifiable Git lock")
	}
	if store == nil {
		store, err = backgroundstore.NewStore()
		if err != nil {
			return err
		}
	}
	old, err := store.Load(id)
	if err != nil || old.WorkDir != path || old.LaunchDir == "" || old.PID != pid {
		return fmt.Errorf("cannot verify the previous background checkout lock")
	}
	lease, err := store.AcquireWorkerLease(id)
	if err != nil {
		return fmt.Errorf("previous background worker still owns this checkout or its lease cannot be verified: %w", err)
	}
	defer lease.Release()
	return unlockBackgroundGitWorktree(ctx, admin, common, path, existing)
}

func (w *backgroundWorkerContext) releaseWorktree() {
	if w.unlockWorktree != nil {
		if err := w.unlockWorktree(); err != nil {
			fmt.Fprintf(os.Stderr, "Warning: failed to unlock background worktree: %v\n", err)
		}
		w.unlockWorktree = nil
	}
	if err := w.worktreeLease.Release(); err != nil {
		fmt.Fprintf(os.Stderr, "Warning: failed to release background worktree lease: %v\n", err)
	}
	w.worktreeLease = nil
}
