package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	backgroundstore "gokin/internal/background"
	"gokin/internal/chat"
	"gokin/internal/claudesources"
	"gokin/internal/gitexec"
	"gokin/internal/hooks"
	"gokin/internal/securefs"
)

func newBackgroundRemoveCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "rm <id>",
		Short: "Remove a finished background job and its unchanged worktree",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			store, err := backgroundstore.NewStore()
			if err != nil {
				return err
			}
			job, err := resolveBackgroundJob(store, args[0])
			if err != nil {
				return err
			}
			job, err = store.Reconcile(job)
			if err != nil {
				return err
			}
			if !job.Terminal() {
				return fmt.Errorf("background job %s is still %s. Run gokin stop %s first", job.ID[:8], job.State, job.ID[:8])
			}
			if err := store.DeleteTerminal(job.ID, func(current backgroundstore.Job) error {
				return removeBackgroundCheckout(cmd, store, current)
			}); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Removed background job %s. Conversation history is kept.\n", job.ID[:8])
			return nil
		},
	}
}

func removeBackgroundCheckout(cmd *cobra.Command, store *backgroundstore.Store, job backgroundstore.Job) error {
	if job.LaunchDir == "" {
		return nil
	}
	if job.SessionID != "" {
		lease, err := chat.AcquireSessionWriterLease(job.SessionID)
		if err != nil {
			return fmt.Errorf("acquire session for worktree removal: %w", err)
		}
		defer lease.Release()
	}
	if missingHookCheckout(job.WorkDir) {
		return nil
	}
	if job.HookWorktree != nil {
		return removeHookBackgroundCheckout(cmd, store, job)
	}
	return removeManagedBackgroundCheckout(cmd.Context(), store, job)
}

func removeHookBackgroundCheckout(cmd *cobra.Command, store *backgroundstore.Store, job backgroundstore.Job) error {
	path := job.WorkDir
	if !job.HookWorktree.MatchesLaunch(job.LaunchDir) || !job.HookWorktree.MatchesCheckout(path) {
		return fmt.Errorf("hook-created background worktree binding changed")
	}
	if err := verifySavedHookCheckout(cmd.Context(), job.LaunchDir, path); err != nil {
		return err
	}
	lease, _, _, err := acquireHookBackgroundLease(store, path)
	if err != nil {
		return fmt.Errorf("acquire checkout for worktree removal: %w", err)
	}
	defer lease.Release()
	if err := rejectActiveCheckoutUsers(store, job); err != nil {
		return err
	}
	if !job.HookWorktree.MatchesCheckout(path) {
		return fmt.Errorf("hook-created background worktree binding changed")
	}
	empty, err := hookWorktreeEmpty(path)
	if err != nil {
		return err
	}
	if !empty {
		return fmt.Errorf("hook-created worktree %s still contains files. The background job is kept", path)
	}
	cfg, err := loadConfiguredConfig(cfgFile)
	if err != nil {
		return err
	}
	if cfg.Bare || bare {
		return fmt.Errorf("no WorktreeRemove hook is enabled for %s", path)
	}
	sources, err := launchClaudeSettingSources(cmd)
	if err != nil {
		return err
	}
	var flags claudesources.FlagSettings
	if claudeFlagSettings != "" {
		flags, err = claudesources.LoadFlagSettings(claudeFlagSettings)
		if err != nil {
			return err
		}
	}
	flagHooks, err := hooks.PrepareClaudeFlagHooks(flags.Hooks)
	if err != nil {
		return err
	}
	manager, err := worktreeHookManager(job.LaunchDir, sources, flagHooks, cfg)
	if err != nil {
		return err
	}
	info := hooks.RuntimeInfo{SessionID: job.SessionID, ProjectDir: job.LaunchDir}
	if job.SessionID != "" {
		info.TranscriptPath, err = chat.SessionSnapshotPath(job.SessionID)
		if err != nil {
			return err
		}
	}
	ctx := hooks.ContextWithRuntimeInfo(cmd.Context(), info)
	ran, hookErr := manager.RemoveWorktree(ctx, job.LaunchDir, path)
	if missingHookCheckout(path) {
		return nil
	}
	if hookErr != nil {
		return fmt.Errorf("WorktreeRemove left %s in place: %w", path, hookErr)
	}
	if !ran {
		return fmt.Errorf("no WorktreeRemove hook is enabled for %s", path)
	}
	return nil
}

func removeManagedBackgroundCheckout(ctx context.Context, store *backgroundstore.Store, job backgroundstore.Job) error {
	if job.ManagedWorktreeID == "" {
		return nil
	}
	ctx, cancel := worktreeGitContext(ctx)
	defer cancel()
	_, common, err := gitexec.WorktreeRepository(ctx, job.LaunchDir)
	if err != nil || filepath.Dir(job.WorkDir) != managedWorktreeDir(common) {
		return fmt.Errorf("background checkout is no longer registered in the launch repository")
	}
	root, err := securefs.OpenCanonicalRoot(job.WorkDir)
	if err != nil {
		return err
	}
	_, err = root.Lstat(".git")
	_ = root.Close()
	if errors.Is(err, os.ErrNotExist) {
		return nil // An unregistered directory remains on disk.
	}
	if err != nil {
		return err
	}
	admin, registered, err := gitexec.LinkedWorktreeDirectories(job.WorkDir)
	if err != nil || registered != common {
		return fmt.Errorf("background checkout is no longer registered in the launch repository")
	}
	lease, err := backgroundstore.AcquireWorktreeLease(admin)
	if err != nil {
		return fmt.Errorf("acquire checkout for worktree removal: %w", err)
	}
	defer lease.Release()
	if readWorktreeIdentifier(admin, backgroundWorktreeIDFile) != job.ManagedWorktreeID {
		return fmt.Errorf("managed background worktree identity changed")
	}
	record, err := securefs.ReadPrivateFile(filepath.Join(admin, backgroundWorktreeRecord), 512)
	if errors.Is(err, os.ErrNotExist) {
		return nil // A pre-existing checkout remains on disk.
	}
	branch, base, ok := strings.Cut(strings.TrimSuffix(string(record), "\n"), "\n")
	if err != nil || !ok || branch != "worktree-"+filepath.Base(job.WorkDir) || base == "" {
		return fmt.Errorf("cannot verify the background checkout's recorded starting point")
	}
	if err := rejectActiveCheckoutUsers(store, job); err != nil {
		return err
	}
	removal, err := gitexec.RemoveUnchangedWorktree(ctx, job.WorkDir, common, base, branch)
	if err != nil {
		return err
	}
	if removal.Removed {
		return nil
	}
	if !removal.Verified {
		return fmt.Errorf("could not verify that background worktree %s is unchanged", job.WorkDir)
	}
	if removal.Files != 0 || removal.IgnoredFiles != 0 || removal.ExtraCommits != 0 {
		return fmt.Errorf("background worktree %s has %d changed or untracked files, %d ignored files, and %d additional commits. The background job is kept",
			job.WorkDir, removal.Files, removal.IgnoredFiles, removal.ExtraCommits)
	}
	return fmt.Errorf("background worktree %s changed its branch or starting commit. The background job is kept", job.WorkDir)
}

func rejectActiveCheckoutUsers(store *backgroundstore.Store, target backgroundstore.Job) error {
	id, err := store.ActiveCheckoutUser(target.WorkDir, target.ID)
	if err != nil {
		return err
	}
	if id != "" {
		return fmt.Errorf("worktree is also in use by background job %s", id[:8])
	}
	return nil
}
