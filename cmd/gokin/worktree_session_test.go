package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"gokin/internal/chat"
	"gokin/internal/gitexec"
	"gokin/internal/testkit"
)

func TestRemovedSessionWorktreeRequiresMatchingRepository(t *testing.T) {
	repo := testkit.ResolvedTempDir(t)
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s %v", args, out, err)
		}
	}
	git("init", "-qb", "main")
	git("-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "--allow-empty", "-qm", "base")
	tree, err := launchWorktree(t.Context(), repo, "gone", "head", true)
	if err != nil {
		t.Fatal(err)
	}
	ids := make(chan string, 8)
	for i := 0; i < cap(ids); i++ {
		go func() { ids <- sessionWorktreeRepositoryID(t.Context(), tree) }()
	}
	state := &chat.SessionState{WorkDir: tree, WorktreeRepositoryID: <-ids}
	if state.WorktreeRepositoryID == "" {
		t.Fatal("starting in a managed checkout did not bind its repository")
	}
	for i := 1; i < cap(ids); i++ {
		if got := <-ids; got != state.WorktreeRepositoryID {
			t.Fatalf("concurrent worktree launch chose a different repository binding %q", got)
		}
	}
	if removedSessionWorktree(t.Context(), repo, state) {
		t.Fatal("existing worktree allowed fallback")
	}
	git("worktree", "remove", tree)
	if !removedSessionWorktree(t.Context(), repo, state) {
		t.Fatal("deleted worktree did not qualify for fallback")
	}
	if err := os.Symlink(filepath.Join(repo, "missing"), tree); err == nil {
		if removedSessionWorktree(t.Context(), repo, state) {
			t.Fatal("dangling symlink was accepted as a deleted worktree")
		}
		if err := os.Remove(tree); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Rename(filepath.Join(repo, ".git"), filepath.Join(repo, "old-git")); err != nil {
		t.Fatal(err)
	}
	git("init", "-qb", "main")
	if removedSessionWorktree(t.Context(), repo, state) {
		t.Fatal("a replacement repository at the same path gained access to a transcript")
	}
}

func TestActiveWorktreeOwnerBoundToSessionAndDirectory(t *testing.T) {
	repo := testkit.ResolvedTempDir(t)
	t.Setenv("XDG_DATA_HOME", testkit.ResolvedTempDir(t))
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s %v", args, out, err)
		}
	}
	git("init", "-qb", "main")
	git("-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "--allow-empty", "-qm", "base")
	var created gitexec.CreatedWorktree
	tree, err := launchManagedWorktreeWithOwnership(t.Context(), repo, "owned", "head", true, false, &created)
	if err != nil {
		t.Fatal(err)
	}
	target, err := gitexec.RegisteredWorktreeAt(tree)
	if err != nil {
		t.Fatal(err)
	}
	saved, err := identifyActiveWorktree(t.Context(), target)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := bindSessionWorktreeOwner(t.Context(), "origin-session", target, saved, created); err != nil || saved.OwnershipID == "" {
		t.Fatalf("record owner: %+v %v", saved, err)
	}
	forged := *saved
	foreign, err := bindSessionWorktreeOwner(t.Context(), "borrowed-session", target, &forged, gitexec.CreatedWorktree{})
	if err != nil || foreign.Owns(target) || forged.OwnershipID != "" {
		t.Fatalf("foreign session inherited removal authority: %v", err)
	}
	if err := os.WriteFile(filepath.Join(tree, "dirty.txt"), []byte("retain"), 0600); err != nil {
		t.Fatal(err)
	}
	restored, err := bindSessionWorktreeOwner(t.Context(), "origin-session", target, saved, gitexec.CreatedWorktree{})
	if err != nil || !restored.Owns(target) || restored.Creation() != created.Creation() {
		t.Fatalf("restore creation baseline: %v", err)
	}
	if result, err := restored.Remove(t.Context()); err != nil || result.Removed || result.Files != 1 {
		t.Fatalf("clean removal changed after resume: %+v %v", result, err)
	}

	original := tree + "-original"
	gitMarker, err := os.ReadFile(filepath.Join(tree, ".git"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tree, original); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(tree, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tree, ".git"), gitMarker, 0600); err != nil {
		t.Fatal(err)
	}
	if same, err := gitexec.RegisteredWorktreeAt(tree); err != nil || same != target {
		t.Fatalf("replacement fixture must retain the Git registration: %+v %v", same, err)
	}
	if _, missing, err := validateActiveWorktree(t.Context(), repo, saved); err == nil || missing {
		t.Fatal("replacement directory with copied Git marker was accepted")
	}
}
