package main

import (
	"context"
	"errors"
	"fmt"
	"io"

	"gokin/internal/background"
	"gokin/internal/chat"
	"gokin/internal/gitexec"
	"gokin/internal/hooks"
	"gokin/internal/securefs"
)

type foregroundHookWorktree struct {
	binding *chat.HookWorktreeBinding
	path    string
	admin   string
	lease   *background.WorkerLease
	git     *gitexec.HookWorktreeRemoval
}

func openForegroundHookWorktree(ctx context.Context, path string, binding *chat.HookWorktreeBinding) (foregroundHookWorktree, error) {
	work := foregroundHookWorktree{binding: binding, path: path}
	if work.binding == nil {
		return work, nil
	}
	work.admin, _, _ = gitexec.LinkedWorktreeDirectories(path)
	var err error
	if work.admin != "" {
		work.lease, err = background.AcquireForegroundWorktreeLease(work.admin)
	} else {
		work.lease, err = background.AcquireHookWorktreePathLease(path, true)
	}
	if err != nil {
		return foregroundHookWorktree{}, fmt.Errorf("open hook-created worktree: %w", err)
	}
	if err := work.verify(ctx); err != nil {
		work.release()
		return foregroundHookWorktree{}, err
	}
	if work.admin != "" {
		gitCtx, cancel := worktreeGitContext(ctx)
		if registered, err := gitexec.IdentifyHookWorktreeRemoval(gitCtx, path); err == nil {
			work.git = &registered
		}
		cancel()
	}
	return work, nil
}

func (w foregroundHookWorktree) release() {
	_ = w.lease.Release()
}

func (w foregroundHookWorktree) verify(ctx context.Context) error {
	ctx, cancel := worktreeGitContext(ctx)
	defer cancel()
	admin, _, _ := gitexec.LinkedWorktreeDirectories(w.path)
	if admin != w.admin || !w.binding.MatchesLaunch(w.binding.LaunchDir) || !w.binding.MatchesCheckout(w.path) ||
		w.git != nil && !w.git.MatchesCheckout() {
		return fmt.Errorf("hook-created worktree binding changed")
	}
	return verifySavedHookCheckout(ctx, w.binding.LaunchDir, w.path)
}

func (w foregroundHookWorktree) finish(ctx context.Context, manager *hooks.Manager, name, resumeID string, in io.Reader, out io.Writer) {
	kept := func(reason string) { printKeptWorktree(out, w.path, resumeID, reason) }
	if err := w.lease.Release(); err != nil {
		kept("Could not release the checkout lease.")
		return
	}
	var lease *background.WorkerLease
	var err error
	if w.admin != "" {
		lease, err = background.AcquireWorktreeLease(w.admin)
	} else {
		lease, err = background.AcquireHookWorktreePathLease(w.path, false)
	}
	if errors.Is(err, background.ErrWorkerLeaseBusy) {
		kept("Another session is using this checkout.")
		return
	}
	if err != nil {
		kept("Could not acquire exclusive checkout access.")
		return
	}
	defer lease.Release()
	if err := w.verify(ctx); err != nil {
		kept(err.Error())
		return
	}
	clean, err := w.clean(ctx)
	if err != nil {
		fmt.Fprintf(out, "Could not verify that the hook-created checkout is clean. %v\n", err)
	}
	var discard *gitexec.HookWorktreeDiscard
	if w.git != nil && !clean {
		gitCtx, cancel := worktreeGitContext(ctx)
		if preview, err := w.git.PreviewDiscard(gitCtx); err == nil {
			discard = &preview
		}
		cancel()
	}
	if name != "" || !clean {
		if discard != nil {
			printSubmoduleDiscard(out, discard.Summary, "A configured WorktreeRemove hook controls cleanup. Git fallback preserves submodule Git data.")
		}
		if !confirmWorktreeRemoval(in, out, w.path) {
			kept("")
			return
		}
	}
	if clean {
		if stillClean, err := w.clean(ctx); err != nil || !stillClean {
			kept("The checkout changed before removal.")
			return
		}
	}
	if err := w.verify(ctx); err != nil {
		kept(err.Error())
		return
	}
	if discard != nil {
		gitCtx, cancel := worktreeGitContext(ctx)
		current, err := w.git.PreviewDiscard(gitCtx)
		cancel()
		if err != nil || current != *discard {
			kept("The checkout changed after removal was confirmed.")
			return
		}
	}
	if err := ctx.Err(); err != nil {
		kept(err.Error())
		return
	}
	ran, hookErr := manager.RemoveWorktree(ctx, w.binding.LaunchDir, w.path)
	if !ran && hookErr == nil && w.git != nil && (clean || discard != nil) {
		gitCtx, cancel := worktreeGitContext(ctx)
		defer cancel()
		if err := w.verify(gitCtx); err != nil {
			kept(err.Error())
			return
		}
		archive, err := w.git.Remove(gitCtx, discard)
		printSubmoduleArchive(out, archive)
		if err != nil && !missingHookCheckout(w.path) {
			kept(fmt.Sprintf("Git worktree cleanup: %v", err))
			return
		}
	}
	switch {
	case missingHookCheckout(w.path):
		fmt.Fprintf(out, "Worktree removed at %q.\n", w.path)
	case hookErr != nil:
		kept(fmt.Sprintf("WorktreeRemove: %v", hookErr))
	case !ran:
		kept("No WorktreeRemove hook is enabled and Git could not safely remove the checkout.")
	default:
		kept("WorktreeRemove left the checkout in place.")
	}
}

func (w foregroundHookWorktree) clean(ctx context.Context) (bool, error) {
	if w.git == nil {
		return hookWorktreeEmpty(w.path)
	}
	gitCtx, cancel := worktreeGitContext(ctx)
	defer cancel()
	state, err := w.git.Inspect(gitCtx)
	if err == nil && !state.Verified {
		if state.SubmoduleIssue != "" {
			err = fmt.Errorf("%s", state.SubmoduleIssue)
		} else {
			err = fmt.Errorf("could not inspect the worktree index or status")
		}
	}
	return state.Clean(), err
}

func hookWorktreeEmpty(path string) (bool, error) {
	root, err := securefs.OpenCanonicalRoot(path)
	if err != nil {
		return false, err
	}
	defer root.Close()
	dir, err := root.Open(".")
	if err != nil {
		return false, err
	}
	defer dir.Close()
	entries, err := dir.ReadDir(1)
	if err != nil && !errors.Is(err, io.EOF) {
		return false, err
	}
	return len(entries) == 0, nil
}
