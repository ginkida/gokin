package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"gokin/internal/background"
	"gokin/internal/claudesources"
	"gokin/internal/gitexec"
)

type foregroundWorktree struct {
	checkout gitexec.RegisteredWorktree
	lease    *background.WorkerLease
}

func openForegroundWorktree(cwd string) (foregroundWorktree, error) {
	roots := claudesources.RepositoryRoots(cwd)
	if len(roots) == 0 {
		return foregroundWorktree{}, nil
	}
	checkout, err := gitexec.RegisteredWorktreeAt(roots[len(roots)-1])
	if err != nil || filepath.Dir(checkout.Path) != managedWorktreeDir(checkout.CommonDir) {
		return foregroundWorktree{}, nil
	}
	lease, err := background.AcquireForegroundWorktreeLease(checkout.AdminDir)
	if err != nil {
		return foregroundWorktree{}, fmt.Errorf("open managed worktree: %w", err)
	}
	if confirmed, err := gitexec.RegisteredWorktreeAt(checkout.Path); err != nil || confirmed != checkout {
		_ = lease.Release()
		return foregroundWorktree{}, fmt.Errorf("managed worktree changed while opening it")
	}
	return foregroundWorktree{checkout: checkout, lease: lease}, nil
}

func (w foregroundWorktree) release() {
	_ = w.lease.Release()
}

func (w foregroundWorktree) finish(ctx context.Context, owner gitexec.CreatedWorktree, name, sessionID string, in io.Reader, out io.Writer) {
	kept := func(reason string) { printKeptWorktree(out, w.checkout.Path, sessionID, reason) }
	if err := w.lease.Release(); err != nil {
		kept("Could not release the checkout lease.")
		return
	}
	// Another session may open the checkout during the handoff. The exclusive
	// lease and the fresh identity check protect against deleting its checkout.
	lease, err := background.AcquireWorktreeLease(w.checkout.AdminDir)
	if errors.Is(err, background.ErrWorkerLeaseBusy) {
		kept("Another session is using this checkout.")
		return
	}
	if err != nil {
		kept("Could not acquire exclusive checkout access.")
		return
	}
	defer lease.Release()

	inspectCtx, cancel := worktreeGitContext(ctx)
	state, err := owner.InspectRemoval(inspectCtx)
	needsDiscard := !state.Clean()
	var preview gitexec.WorktreeDiscard
	if err == nil && state.Verified && needsDiscard {
		preview, err = owner.PreviewDiscard(inspectCtx)
	}
	cancel()
	if state.SubmoduleIssue != "" {
		kept(state.SubmoduleIssue)
		return
	}
	if err != nil {
		kept(fmt.Sprintf("Could not verify the checkout for removal. %v", err))
		return
	}
	if !state.Verified {
		kept("Could not verify the checkout for removal.")
		return
	}
	if name != "" || needsDiscard {
		if needsDiscard {
			state = preview.Summary
			fmt.Fprintf(out, "Removing will discard %d changed or untracked files, %d ignored files and %d additional commits.\n", state.Files, state.IgnoredFiles, state.ExtraCommits)
			printSubmoduleDiscard(out, state, "Submodule Git data will be preserved.")
			if preview.RetainedBranch != "" {
				fmt.Fprintf(out, "Branch %q and its commits will be kept.\n", preview.RetainedBranch)
			}
		}
		if !confirmWorktreeRemoval(in, out, w.checkout.Path) {
			kept("")
			return
		}
	}
	removeCtx, cancel := worktreeGitContext(ctx)
	defer cancel()
	var result gitexec.WorktreeRemoval
	if needsDiscard {
		result, err = owner.RemoveDiscarded(removeCtx, preview, func() bool { return removeCtx.Err() == nil })
	} else {
		result, err = owner.Remove(removeCtx)
	}
	if !result.Removed {
		kept("Could not remove the checkout safely.")
	} else {
		fmt.Fprintf(out, "Worktree removed at %q.\n", w.checkout.Path)
	}
	if err != nil {
		fmt.Fprintf(out, "Worktree cleanup: %v\n", err)
	}
	printSubmoduleArchive(out, result.SubmoduleArchive)
}

func printSubmoduleDiscard(out io.Writer, state gitexec.WorktreeRemoval, recovery string) {
	if state.SubmoduleChanges() {
		fmt.Fprintf(out, "Submodules contain %d changed or untracked files and %d ignored files.\n", state.SubmoduleFiles, state.SubmoduleIgnoredFiles)
		if state.SubmoduleHeadChanged {
			fmt.Fprintln(out, "A submodule is checked out at a different commit from the recorded gitlink.")
		}
		fmt.Fprintln(out, recovery)
	}
}

func printSubmoduleArchive(out io.Writer, archive string) {
	if archive != "" {
		fmt.Fprintf(out, "Submodule Git data saved at %q.\n", archive)
	}
}

func printKeptWorktree(out io.Writer, path, sessionID, reason string) {
	if reason != "" {
		fmt.Fprintln(out, reason)
	}
	fmt.Fprintf(out, "Worktree kept at %q.", path)
	if sessionID != "" {
		fmt.Fprintf(out, " Resume with gokin --resume %s.", sessionID)
	}
	fmt.Fprintln(out)
}

func confirmWorktreeRemoval(in io.Reader, out io.Writer, path string) bool {
	fmt.Fprintf(out, "Keep or remove worktree %q? [keep/REMOVE] ", path)
	answer, err := bufio.NewReader(io.LimitReader(in, 64)).ReadString('\n')
	return err == nil && strings.EqualFold(strings.TrimSpace(answer), "remove")
}
