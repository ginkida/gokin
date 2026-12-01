package app

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"

	"gokin/internal/background"
	"gokin/internal/chat"
	"gokin/internal/gitexec"
	"gokin/internal/permission"
	"gokin/internal/security"
	"gokin/internal/tools"
)

// The foreground worktree tools currently require an explicit ceiling of
// tools whose workspace state can be rebound without using the launch root.
var sessionWorktreeTools = []string{
	tools.EnterWorktreeName, tools.ExitWorktreeName,
	"read", "glob", "grep", "list_dir", "tree", "diff",
	"write", "edit", "notebook_edit", "run_tests", "verify_code",
	"bash", "git_status", "git_diff", "git_log", "git_blame",
}

func (b *Builder) registerSessionWorktreeTools() error {
	ceiling := b.options.StartupToolCapabilityAllowed
	hasControls := slices.Contains(ceiling, tools.EnterWorktreeName) || slices.Contains(ceiling, tools.ExitWorktreeName)
	if !hasControls && !b.options.ResumeActiveWorktree {
		return nil
	}
	if !b.options.NonInteractive || b.options.CreateSessionWorktree == nil || b.options.Bare {
		return fmt.Errorf("workspace controls require a non-bare headless CLI session")
	}
	if ceiling == nil {
		return fmt.Errorf("resuming an active worktree requires an explicit tool ceiling")
	}
	if !b.options.ResumeActiveWorktree && (!slices.Contains(ceiling, tools.EnterWorktreeName) || !slices.Contains(ceiling, tools.ExitWorktreeName)) {
		return fmt.Errorf("select both enter_worktree and exit_worktree in --tools")
	}
	for _, name := range ceiling {
		if !slices.Contains(sessionWorktreeTools, name) {
			return fmt.Errorf("tool %s is unavailable with foreground workspace controls", name)
		}
	}
	launchDir := b.workDir
	var original tools.ExecutorWorkspace
	var active gitexec.RegisteredWorktree
	var owned gitexec.CreatedWorktree
	var releaseActive func()

	install := func(ctx context.Context, target gitexec.RegisteredWorktree, created gitexec.CreatedWorktree, saved *chat.ActiveWorktree, resume bool) error {
		var pendingRelease func()
		if target != active {
			release, err := acquireSessionCheckout(b.ctx, target)
			if err != nil {
				return err
			}
			pendingRelease = release
			defer func() {
				if pendingRelease != nil {
					pendingRelease()
				}
			}()
		}
		if saved != nil && b.options.ValidateActiveWorktree != nil {
			confirmed, missing, err := b.options.ValidateActiveWorktree(ctx, launchDir, saved)
			if err != nil {
				return err
			}
			if missing || confirmed != target {
				return fmt.Errorf("saved worktree changed while acquiring the checkout")
			}
		}
		if saved != nil && b.options.BindActiveWorktreeOwner != nil && target != active {
			var err error
			created, err = b.options.BindActiveWorktreeOwner(ctx, b.session.GetID(), target, saved, created)
			if err != nil {
				return fmt.Errorf("bind active worktree owner: %w", err)
			}
		} else if saved != nil && target == active {
			if current := b.session.ActiveWorktree(); current != nil {
				saved.OwnershipID = current.OwnershipID
			}
		}
		previous := b.executor.WorkspaceBinding()
		binding := b.sessionWorktreeBinding(previous, target.Path, ceiling)
		if resume {
			restoreWorktreeShellDirectory(binding, saved.ShellDir)
			if err := b.executor.BindRestoredWorkspace(binding); err != nil {
				return err
			}
			restoreWorktreeShellDirectory(previous, saved.OriginalShellDir)
		} else if err := b.executor.BindToolWorkspace(ctx, binding); err != nil {
			return err
		}
		if active.Path == "" {
			original = previous
		}
		if target != active {
			owned = created
			if releaseActive != nil {
				releaseActive()
			}
			releaseActive, pendingRelease = pendingRelease, nil
		}
		active = target
		if saved != nil {
			saved.ShellDir = binding.ShellWorkingDirectory()
			saved.OriginalShellDir = original.ShellWorkingDirectory()
		}
		b.session.SetActiveWorktree(saved)
		return nil
	}
	b.restoreActiveWorktree = func(ctx context.Context) (string, error) {
		saved := b.session.ActiveWorktree()
		if saved == nil {
			return "", nil
		}
		if b.options.ValidateActiveWorktree == nil {
			return "", fmt.Errorf("saved active worktree validation is unavailable")
		}
		target, missing, err := b.options.ValidateActiveWorktree(ctx, launchDir, saved)
		if err != nil {
			return "", err
		}
		if missing {
			restoreWorktreeShellDirectory(b.executor.WorkspaceBinding(), saved.OriginalShellDir)
			b.session.SetActiveWorktree(nil)
			return saved.Path, nil
		}
		return "", install(ctx, target, gitexec.CreatedWorktree{}, saved, true)
	}

	enter := tools.NewWorkspaceControlTool(tools.EnterWorktreeName, func(ctx context.Context, args map[string]any) (tools.ToolResult, error) {
		path, _ := args["path"].(string)
		var created gitexec.CreatedWorktree
		if path == "" {
			if active.Path != "" {
				return tools.NewErrorResult("exit the active worktree before creating another"), nil
			}
			name, _ := args["name"].(string)
			var err error
			path, created, err = b.options.CreateSessionWorktree(ctx, launchDir, name)
			if err != nil {
				return tools.NewErrorResult(err.Error()), nil
			}
		}
		target, err := gitexec.ResolveWorktreeEntry(ctx, launchDir, active.Path, path)
		if err != nil {
			return tools.NewErrorResult(err.Error()), nil
		}
		managed := filepath.Join(filepath.Dir(target.CommonDir), ".claude", "worktrees")
		rel, err := filepath.Rel(managed, target.Path)
		if err != nil || rel == "." || !filepath.IsLocal(rel) {
			return tools.NewErrorResult("the checkout must be in this repository's .claude/worktrees directory"), nil
		}
		var saved *chat.ActiveWorktree
		if b.cfg.Session.Enabled && b.options.IdentifyActiveWorktree != nil {
			saved, err = b.options.IdentifyActiveWorktree(ctx, target)
			if err != nil {
				return tools.NewErrorResult(err.Error()), nil
			}
		}
		branch, err := gitexec.RunWorktreeGit(ctx, target.Path, "rev-parse", "--abbrev-ref", "HEAD")
		if err != nil {
			return tools.NewErrorResult(err.Error()), nil
		}
		if err := install(ctx, target, created, saved, false); err != nil {
			return tools.NewErrorResult(err.Error()), nil
		}
		message := "Entered worktree " + target.Path
		data := map[string]any{"worktreePath": target.Path, "message": message}
		if branch != "HEAD" {
			data["worktreeBranch"] = branch
		}
		return tools.NewSuccessResultWithData(message, data), nil
	})
	exit := tools.NewWorkspaceControlTool(tools.ExitWorktreeName, func(ctx context.Context, args map[string]any) (tools.ToolResult, error) {
		if active.Path == "" {
			return tools.NewErrorResult("no worktree entered by this session"), nil
		}
		action, _ := args["action"].(string)
		discard, _ := args["discard_changes"].(bool)
		branch, _ := gitexec.RunWorktreeGit(ctx, active.Path, "rev-parse", "--abbrev-ref", "HEAD")
		restoredDir := original.ShellWorkingDirectory()
		message := "Returned to " + restoredDir + " and kept worktree " + active.Path
		var removal gitexec.WorktreeRemoval
		var removalErr error
		var commit func() error
		if action == "remove" {
			if !owned.Owns(active) {
				return tools.NewErrorResult("validation error: this session does not own the worktree. Use action keep to leave it in place"), nil
			}
			var preview gitexec.WorktreeDiscard
			var approvalCurrent func() bool
			if discard {
				var err error
				preview, err = owned.PreviewDiscard(ctx)
				if err != nil {
					return tools.NewErrorResult("validation error: " + err.Error()), nil
				}
				summary := preview.Summary
				reason := fmt.Sprintf("Permanently discard changes in worktree %s on branch %s (%d changed or untracked files, %d ignored files, %d additional commits). This also removes the creation branch and its reflog.",
					active.Path, branch, summary.Files, summary.IgnoredFiles, summary.ExtraCommits)
				if preview.RetainedBranch != "" {
					reason += fmt.Sprintf(" Branch %q and its commits will be kept.", preview.RetainedBranch)
				}
				if summary.SubmoduleChanges() {
					reason += fmt.Sprintf(" Submodules contain %d changed or untracked files and %d ignored files. Submodule Git data will be preserved.", summary.SubmoduleFiles, summary.SubmoduleIgnoredFiles)
					if summary.SubmoduleHeadChanged {
						reason += " A submodule is checked out at a different commit from the recorded gitlink."
					}
				}
				approvalCurrent, err = b.permManager.ConfirmWorktreeDiscard(permission.ContextWithWorkDir(ctx, active.Path), reason)
				if err != nil {
					return tools.NewPolicyBlockedResult(tools.PolicyBlockPermission, err.Error()), nil
				}
			}
			commit = func() error {
				if discard {
					removal, removalErr = owned.RemoveDiscarded(ctx, preview, approvalCurrent)
				} else {
					removal, removalErr = owned.Remove(ctx)
				}
				switch {
				case removal.Removed:
					return nil
				case removalErr != nil:
					if removal.SubmoduleArchive != "" {
						return fmt.Errorf("%w. Submodule Git data saved at %q", removalErr, removal.SubmoduleArchive)
					}
					return removalErr
				case removal.SubmoduleIssue != "":
					return fmt.Errorf("%s", removal.SubmoduleIssue)
				case removal.Verified && removal.SubmoduleChanges():
					return fmt.Errorf("worktree has submodule changes. Use action keep to preserve it or request confirmation with discard_changes")
				case removal.Verified && !removal.Clean():
					return fmt.Errorf("worktree changed since creation (%d changed or untracked files, %d ignored files, %d additional commits). Use action keep to preserve it or request confirmation with discard_changes",
						removal.Files, removal.IgnoredFiles, removal.ExtraCommits)
				default:
					return fmt.Errorf("could not verify the worktree is unchanged and idle. Use action keep to preserve it")
				}
			}
			message = "Returned to " + restoredDir + " and removed worktree " + active.Path
		}
		if err := b.executor.BindToolWorkspaceAfter(ctx, original, commit); err != nil {
			if action == "remove" {
				return tools.NewErrorResult("validation error: " + err.Error()), nil
			}
			return tools.NewErrorResult(err.Error()), nil
		}
		if removalErr != nil {
			message += ". " + removalErr.Error()
		}
		discardedFiles := removal.Files + removal.IgnoredFiles + removal.SubmoduleFiles + removal.SubmoduleIgnoredFiles
		discardedCommits := 0
		if removal.BranchRemoved {
			discardedCommits = removal.ExtraCommits
		}
		if discard && (discardedFiles != 0 || discardedCommits != 0) {
			message += fmt.Sprintf(". Discarded %d files and %d additional commits", discardedFiles, discardedCommits)
		}
		data := map[string]any{"action": action, "originalCwd": restoredDir, "worktreePath": active.Path, "message": message}
		if removal.SubmoduleArchive != "" {
			archive := fmt.Sprintf("Submodule Git data saved at %q.", removal.SubmoduleArchive)
			message += ". " + archive
			data["message"] = message
			data["submoduleArchive"] = removal.SubmoduleArchive
		}
		if discard {
			data["discardedFiles"] = discardedFiles
			if removal.BranchRemoved {
				data["discardedCommits"] = discardedCommits
			}
		}
		if branch != "" && branch != "HEAD" {
			data["worktreeBranch"] = branch
		}
		active = gitexec.RegisteredWorktree{}
		owned = gitexec.CreatedWorktree{}
		if releaseActive != nil {
			releaseActive()
			releaseActive = nil
		}
		original = tools.ExecutorWorkspace{}
		b.session.SetActiveWorktree(nil)
		return tools.NewSuccessResultWithData(message, data), nil
	})
	if err := b.registry.Register(enter); err != nil {
		return err
	}
	return b.registry.Register(exit)
}

// RestoreActiveWorktree rebinds a validated saved checkout after the CLI
// acquires the session writer lease and before any model request can run.
func (a *App) RestoreActiveWorktree(ctx context.Context) (string, error) {
	if a.session.ActiveWorktree() == nil {
		return "", nil
	}
	if a.restoreActiveWorktree == nil {
		return "", fmt.Errorf("resuming this active worktree is unavailable in the current invocation")
	}
	return a.restoreActiveWorktree(ctx)
}

func acquireSessionCheckout(ctx context.Context, target gitexec.RegisteredWorktree) (func(), error) {
	lease, err := background.AcquireWorktreeLease(target.AdminDir)
	if errors.Is(err, background.ErrWorkerLeaseBusy) {
		return nil, fmt.Errorf("worktree is in use by another Gokin session")
	}
	if err != nil {
		return nil, fmt.Errorf("cannot acquire checkout: %w", err)
	}
	if confirmed, err := gitexec.RegisteredWorktreeAt(target.Path); err != nil || confirmed != target {
		_ = lease.Release()
		return nil, fmt.Errorf("worktree registration changed while acquiring the checkout")
	}
	release := func() { _ = lease.Release() }
	stop := context.AfterFunc(ctx, release)
	return func() {
		if stop() {
			release()
		}
	}, nil
}

func (b *Builder) sessionWorktreeBinding(previous tools.ExecutorWorkspace, checkout string, ceiling []string) tools.ExecutorWorkspace {
	registry := tools.CloneForegroundWorktreeRegistry(b.registry, checkout, ceiling)
	sandbox := bashSandboxConfig(b.cfg)
	if previous.SandboxPolicy != nil {
		sandbox = previous.SandboxPolicy.Config()
	}
	policy := security.NewSandboxPolicy(checkout, sandbox)
	tools.SetSandboxPolicyOnRegistry(registry, policy)
	validator := security.NewWorkspacePathValidator(checkout, []string{checkout}, false)
	return tools.ExecutorWorkspace{
		Registry: registry, WorkDir: checkout, SandboxPolicy: policy,
		AllowsPath: func(path string) bool {
			_, err := validator.Validate(path)
			return err == nil
		},
		RequestAccess: func(context.Context, string, string) (bool, error) {
			return false, nil
		},
	}
}

func restoreWorktreeShellDirectory(binding tools.ExecutorWorkspace, dir string) {
	if shell, ok := binding.Registry.Get("bash"); ok {
		if bash, ok := shell.(*tools.BashTool); ok {
			bash.RestoreWorkingDirectory(dir)
		}
	}
}
