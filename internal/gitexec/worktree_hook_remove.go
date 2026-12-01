package gitexec

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strings"
)

// HookWorktreeRemoval binds a registered checkout selected by WorktreeCreate
// to its original Git state. It authorizes checkout removal only.
type HookWorktreeRemoval struct {
	owned CreatedWorktree
}

func IdentifyHookWorktreeRemoval(ctx context.Context, path string) (HookWorktreeRemoval, error) {
	checkout, err := RegisteredWorktreeAt(path)
	if err != nil {
		return HookWorktreeRemoval{}, err
	}
	owned, err := captureWorktreeDirectories(ctx, checkout)
	if err != nil {
		return HookWorktreeRemoval{}, err
	}
	worktree := HookWorktreeRemoval{owned: owned}
	run, err := worktree.command(ctx)
	if err != nil {
		return HookWorktreeRemoval{}, err
	}
	head, ref, err := worktreeHead(run)
	if err != nil {
		return HookWorktreeRemoval{}, err
	}
	worktree.owned.base = head
	if ref != "HEAD" {
		worktree.owned.branch = strings.TrimPrefix(ref, "refs/heads/")
	}
	return worktree, nil
}

func (w HookWorktreeRemoval) command(ctx context.Context) (func(...string) (string, error), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	checkout := w.owned.checkout
	if !w.MatchesCheckout() || !worktreeIdle(checkout.AdminDir) {
		return nil, fmt.Errorf("hook-created worktree registration or idle state could not be verified")
	}
	return worktreeRemovalCommand(ctxWithWorktreeGit(ctx, w.owned.gitPath), checkout.Path, checkout.AdminDir, checkout.CommonDir, w.owned.branch)
}

func (w HookWorktreeRemoval) MatchesCheckout() bool {
	checkout, err := RegisteredWorktreeAt(w.owned.checkout.Path)
	return err == nil && w.owned.Owns(checkout)
}

func (w HookWorktreeRemoval) Inspect(ctx context.Context) (WorktreeRemoval, error) {
	run, err := w.command(ctx)
	if err != nil {
		return WorktreeRemoval{}, err
	}
	return inspectWorktreeRemoval(ctxWithWorktreeGit(ctx, w.owned.gitPath), run, w.owned.checkout, w.owned.base, w.owned.branch), nil
}

// HookWorktreeDiscard seals the Git state and files covered by a discard choice.
type HookWorktreeDiscard struct {
	Summary WorktreeRemoval

	checkout RegisteredWorktree
	head     string
	ref      string
	digest   [sha256.Size]byte
}

func (w HookWorktreeRemoval) PreviewDiscard(ctx context.Context) (HookWorktreeDiscard, error) {
	run, err := w.command(ctx)
	if err != nil {
		return HookWorktreeDiscard{}, err
	}
	return w.captureDiscard(ctx, run)
}

func (w HookWorktreeRemoval) captureDiscard(ctx context.Context, run func(...string) (string, error)) (HookWorktreeDiscard, error) {
	head, ref, err := worktreeHead(run)
	if err != nil {
		return HookWorktreeDiscard{}, err
	}
	var submodules worktreeSubmoduleInspection
	state := inspectWorktreeRemovalWithModules(ctxWithWorktreeGit(ctx, w.owned.gitPath), run, w.owned.checkout, w.owned.base, w.owned.branch, &submodules)
	if !state.Verified {
		return HookWorktreeDiscard{}, fmt.Errorf("could not verify hook-created worktree changes for discard")
	}
	checkout := w.owned.checkout
	digest, err := fingerprintDiscardFiles(ctx, checkout, submodules.modules)
	if err != nil {
		return HookWorktreeDiscard{}, err
	}
	if current, currentRef, err := worktreeHead(run); err != nil || current != head || currentRef != ref ||
		!w.MatchesCheckout() || !worktreeIdle(checkout.AdminDir) {
		return HookWorktreeDiscard{}, fmt.Errorf("hook-created checkout changed while inspecting it")
	}
	return HookWorktreeDiscard{checkout: checkout, head: head, ref: ref, digest: digest, Summary: state}, nil
}

// Remove removes the registered checkout without deleting any branch. A nil
// discard requires the original HEAD and branch and a clean working tree.
func (w HookWorktreeRemoval) Remove(ctx context.Context, discard *HookWorktreeDiscard) (string, error) {
	run, err := w.command(ctx)
	if err != nil {
		return "", err
	}
	var archive bool
	if discard != nil {
		current, err := w.captureDiscard(ctx, run)
		if err != nil || current != *discard {
			return "", fmt.Errorf("hook-created worktree changed since discard was requested")
		}
		archive = current.Summary.archiveSubmodules
	} else {
		state := inspectWorktreeRemoval(ctxWithWorktreeGit(ctx, w.owned.gitPath), run, w.owned.checkout, w.owned.base, w.owned.branch)
		if !state.Clean() {
			return "", fmt.Errorf("hook-created worktree is no longer clean")
		}
		archive = state.archiveSubmodules
	}
	if !w.MatchesCheckout() || !worktreeIdle(w.owned.checkout.AdminDir) {
		return "", fmt.Errorf("hook-created worktree registration or idle state changed")
	}
	return removeInspectedCheckout(ctx, run, w.owned.checkout, discard != nil, archive)
}

// Clean reports whether the working tree, branch, and commit still match the baseline.
func (state WorktreeRemoval) Clean() bool {
	return state.Verified && state.Files == 0 && state.IgnoredFiles == 0 && !state.HeadChanged && !state.BranchChanged && !state.SubmoduleChanges()
}

func (state WorktreeRemoval) SubmoduleChanges() bool {
	return state.SubmoduleFiles != 0 || state.SubmoduleIgnoredFiles != 0 || state.SubmoduleHeadChanged
}

func worktreeHead(run func(...string) (string, error)) (string, string, error) {
	head, err := run("rev-parse", "--verify", "HEAD")
	if err != nil || !validCommitID(head) {
		return "", "", fmt.Errorf("could not verify worktree HEAD")
	}
	ref, err := run("rev-parse", "--symbolic-full-name", "HEAD")
	if err != nil || (ref != "HEAD" && !strings.HasPrefix(ref, "refs/heads/")) {
		return "", "", fmt.Errorf("could not verify worktree branch")
	}
	return head, ref, nil
}
