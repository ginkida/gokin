package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	backgroundstore "gokin/internal/background"
	"gokin/internal/chat"
	"gokin/internal/claudesources"
	"gokin/internal/gitexec"
	"gokin/internal/hooks"
	"gokin/internal/securefs"
)

var worktreeNameSegment = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

func normalizeWorktreeArgs(args []string) []string {
	normalized := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			return append(normalized, args[i:]...)
		}
		if arg == "--worktree" || arg == "-w" {
			value := ""
			if i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				value = args[i+1]
				i++
			}
			normalized = append(normalized, "--worktree="+value)
			continue
		}
		normalized = append(normalized, arg)
	}
	return normalized
}

func launchConfiguredWorktree(ctx context.Context, cwd, name string, sources claudesources.Selection, flags claudesources.FlagSettings, minimal, preserveExisting, background bool, created *gitexec.CreatedWorktree) (string, error) {
	if minimal {
		sources = claudesources.Selection(claudesources.User | claudesources.Project | claudesources.Local)
	}
	userDir, _ := hooks.ClaudeUserSettingsDir()
	base, err := hooks.ReadClaudeWorktreeBaseRef(cwd, userDir, hooks.ClaudeManagedSettingsDir(), sources, flags.WorktreeBaseRef)
	if err != nil {
		return "", err
	}
	return launchManagedWorktreeWithOwnership(ctx, cwd, name, base, preserveExisting || flags.SandboxEnabled, background, created)
}

func launchClaudeSettingSources(cmd *cobra.Command) (claudesources.Selection, error) {
	if (cmd != nil && cmd.Flags().Changed("setting-sources")) || (cmd == nil && claudeSettingSources != "") {
		return claudesources.Parse(claudeSettingSources)
	}
	return 0, nil
}

func launchWorktree(ctx context.Context, cwd, name string, baseRef claudesources.WorktreeBaseRef, preserveExisting bool) (string, error) {
	return launchManagedWorktree(ctx, cwd, name, baseRef, preserveExisting, false)
}

func launchManagedWorktree(ctx context.Context, cwd, name string, baseRef claudesources.WorktreeBaseRef, preserveExisting, background bool) (string, error) {
	return launchManagedWorktreeWithOwnership(ctx, cwd, name, baseRef, preserveExisting, background, nil)
}

func launchManagedWorktreeWithOwnership(ctx context.Context, cwd, name string, baseRef claudesources.WorktreeBaseRef, preserveExisting, background bool, created *gitexec.CreatedWorktree) (string, error) {
	review, err := parseWorktreeReview(name)
	if err != nil {
		return "", err
	}
	if review.number != "" {
		name = "pr-" + review.number
	}
	if name == "" {
		name = "session-" + uuid.NewString()[:12]
	}
	if len(name) > 64 {
		return "", fmt.Errorf("worktree name must be at most 64 characters")
	}
	for segment := range strings.SplitSeq(name, "/") {
		if segment == "." || segment == ".." || !worktreeNameSegment.MatchString(segment) {
			return "", fmt.Errorf("invalid worktree name %q: use letters, numbers, dots, underscores and dashes in each path segment", name)
		}
	}
	name = strings.ReplaceAll(name, "/", "+")
	ctx, cancel := worktreeGitContext(ctx)
	defer cancel()
	top, common, err := gitexec.WorktreeRepository(ctx, cwd)
	if err != nil {
		return "", fmt.Errorf("--worktree requires a Git checkout: %w", err)
	}
	root, err := securefs.OpenCanonicalRoot(filepath.Dir(common))
	if err != nil {
		return "", err
	}
	defer root.Close()
	for _, directory := range []string{".claude", filepath.Join(".claude", "worktrees")} {
		if err := root.Mkdir(directory, 0700); err != nil && !os.IsExist(err) {
			return "", err
		}
		info, err := root.Lstat(directory)
		if err != nil || !info.IsDir() {
			return "", fmt.Errorf("worktree directory %s must be a real directory", directory)
		}
	}
	path := filepath.Join(managedWorktreeDir(common), name)
	branch := "worktree-" + name
	base := "HEAD"
	if review.number != "" {
		base, err = fetchWorktreeReview(ctx, top, common, review)
		if err != nil {
			return "", err
		}
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		if err != nil {
			return "", err
		}
		if err := verifyManagedWorktree(path, common); err != nil {
			return "", err
		}
		if !background {
			if err := preserveForegroundWorktree(path); err != nil {
				return "", err
			}
		}
		if !preserveExisting && review.number == "" && baseRef != claudesources.WorktreeBaseHead &&
			!hooks.ClaudeWorktreeSandboxBlocksRefresh(filepath.Dir(common), path) {
			checkout, err := gitexec.RegisteredWorktreeAt(path)
			if err != nil || checkout.CommonDir != common {
				return "", fmt.Errorf("verify existing checkout for refresh")
			}
			lease, err := backgroundstore.AcquireWorktreeLease(checkout.AdminDir)
			if errors.Is(err, backgroundstore.ErrWorkerLeaseBusy) {
				return path, nil
			}
			if err != nil {
				return "", fmt.Errorf("reserve worktree %s for refresh: %w", path, err)
			}
			defer lease.Release()
			if err := gitexec.RefreshNamedWorktree(ctx, path, common, branch); err != nil {
				return "", fmt.Errorf("refresh worktree %s: %w", path, err)
			}
		}
		return path, nil
	}
	if review.number == "" && baseRef != claudesources.WorktreeBaseHead {
		base = gitexec.FreshWorktreeBase(ctx, top, common)
	}
	start := base
	if created != nil {
		start, err = gitexec.RunWorktreeGit(ctx, top, "rev-parse", "--verify", base+"^{commit}")
		if err != nil {
			return "", err
		}
	}
	if _, err := gitexec.RunWorktreeGit(ctx, top, "worktree", "add", "--no-checkout", "--no-track", "-b", branch, "--", path, start); err != nil {
		return "", err
	}
	if err := gitexec.CheckoutWorktree(ctx, path, common); err != nil {
		return "", fmt.Errorf("worktree registered at %s but checkout failed: %w", path, err)
	}
	if created != nil {
		ownership, err := gitexec.IdentifyCreatedWorktree(ctx, path, common, start, branch)
		if err != nil {
			return "", fmt.Errorf("worktree created at %s but its identity could not be captured: %w", path, err)
		}
		*created = ownership
	}
	if err := gitexec.CopyWorktreeIncludes(ctx, filepath.Dir(common), path, false); err != nil {
		return "", fmt.Errorf("worktree registered at %s but .worktreeinclude failed: %w", path, err)
	}
	if review.number == "" && base != "HEAD" {
		_ = gitexec.RecordWorktreeRefreshBase(path, common, branch, base)
	}
	if background {
		if err := recordBackgroundWorktree(ctx, path, branch); err != nil {
			return "", fmt.Errorf("record background worktree: %w", err)
		}
	}
	return path, nil
}

func worktreeGitContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if runtime.GOOS != "windows" {
		ctx = gitexec.WithExecutable(ctx, "/usr/bin/git")
	}
	return context.WithTimeout(ctx, 2*time.Minute)
}

func managedWorktreeDir(common string) string {
	return filepath.Join(filepath.Dir(common), ".claude", "worktrees")
}

func verifyManagedWorktree(path, common string) error {
	registered, err := gitexec.RegisteredWorktreeAt(path)
	if err != nil {
		return fmt.Errorf("cannot verify worktree path %s: %w", path, err)
	}
	if registered.CommonDir != common {
		return fmt.Errorf("worktree path %s is occupied by an unregistered checkout or another repository", path)
	}
	return nil
}

// A foreign-project resume can select only a registered managed checkout of
// the caller's own repository. The normal loader still checks the exact ID,
// recorded workspace, and retained policy before the application starts.
func savedManagedWorktree(ctx context.Context, cwd, sessionID string) (string, *chat.SessionState) {
	ctx, cancel := worktreeGitContext(ctx)
	defer cancel()
	history, err := chat.NewHistoryManager()
	if err != nil {
		return "", nil
	}
	state, err := history.LoadFull(sessionID)
	if err != nil || state == nil || state.ID != sessionID || state.HookWorktree != nil {
		return "", nil
	}
	path := filepath.Clean(state.WorkDir)
	if !filepath.IsAbs(path) || path != state.WorkDir {
		return "", nil
	}
	if checkout, err := gitexec.ResolveWorktreeEntry(ctx, cwd, "", path); err == nil {
		if filepath.Dir(path) != managedWorktreeDir(checkout.CommonDir) {
			return "", nil
		}
		if state.WorktreeRepositoryID == "" || readWorktreeRepositoryID(checkout.CommonDir) == state.WorktreeRepositoryID {
			return path, nil
		}
		return "", nil
	}
	if removedSessionWorktree(ctx, cwd, state) {
		return "", state
	}
	return "", nil
}

func loadLaunchWorkspacePolicy(ctx context.Context, workDir, resumeID string, latest, followWorktree, recoverRemoved, followHookWorktree bool) (string, *chat.SessionState, error) {
	state, err := loadRunPolicySession(resumeID, latest, workDir)
	if err == nil && state != nil && state.WorktreeRepositoryID != "" {
		_, common, verifyErr := gitexec.LinkedWorktreeDirectories(workDir)
		if verifyErr != nil || verifyManagedWorktree(workDir, common) != nil || readWorktreeRepositoryID(common) != state.WorktreeRepositoryID {
			return workDir, nil, fmt.Errorf("could not verify the saved session's worktree repository")
		}
	}
	if kind, _ := chat.SessionLoadErrorKindOf(err); kind == chat.SessionLoadKindForeignProject && !latest {
		if followWorktree {
			launch, activeErr := launchDirForActiveWorktree(ctx, workDir, resumeID)
			if activeErr != nil {
				return workDir, nil, activeErr
			}
			if launch != "" {
				state, err = loadRunPolicySession(resumeID, false, launch)
				return launch, state, err
			}
		}
		if followHookWorktree {
			if hook, hookErr := loadSavedHookWorktree(workDir, resumeID); hookErr == nil {
				if followWorktree && verifySavedHookCheckout(ctx, workDir, hook.WorkDir) == nil {
					return loadLaunchWorkspacePolicy(ctx, hook.WorkDir, resumeID, false, false, false, false)
				}
				if recoverRemoved && missingHookCheckout(hook.WorkDir) {
					return workDir, hook, nil
				}
			}
		}
		if !followWorktree && !recoverRemoved {
			return workDir, state, err
		}
		if saved, removed := savedManagedWorktree(ctx, workDir, resumeID); saved != "" && followWorktree {
			state, err = loadRunPolicySession(resumeID, false, saved)
			return saved, state, err
		} else if removed != nil && recoverRemoved {
			return workDir, removed, nil
		}
	}
	return workDir, state, err
}
