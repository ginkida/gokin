package agent

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"gokin/internal/gitexec"
	"gokin/internal/testkit"
)

func TestSweepSubagentWorktreesPreservesUnverifiedAndActiveWork(t *testing.T) {
	repo := initGitRepo(t, map[string]string{"tracked.txt": "base\n", ".gitignore": "*.local\n"})
	checkouts := map[string]*isolatedWorkspace{}
	for _, name := range []string{"old-clean", "recent", "dirty", "staged", "untracked", "ignored", "commit", "manual", "active", "interrupted", "current", "unrecorded"} {
		ws, err := prepareIsolatedWorkspace(t.Context(), repo, workspaceIsolationWorktree, "head")
		if err != nil {
			t.Fatal(err)
		}
		checkouts[name] = ws
		t.Cleanup(func() {
			if _, err := os.Stat(ws.Root); err == nil {
				_, _ = exec.Command("git", "-C", repo, "worktree", "unlock", ws.Root).CombinedOutput()
				runGit(t, repo, "worktree", "remove", "--force", ws.Root)
			}
			if ws.lock != nil {
				ws.lock.lease.Release()
			}
			_ = os.RemoveAll(filepath.Dir(ws.Root))
		})
		switch name {
		case "active":
		case "interrupted":
			ws.lock.lease.Release()
		default:
			if err := ws.releaseWorktreeLock(); err != nil {
				t.Fatal(err)
			}
		}
		if name != "recent" {
			old := time.Now().Add(-48 * time.Hour)
			if err := os.Chtimes(filepath.Join(filepath.Dir(ws.Root), agentWorktreeOwnerFile), old, old); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, entry := range []struct{ checkout, path string }{
		{"dirty", "tracked.txt"}, {"staged", "staged.txt"}, {"untracked", "untracked.txt"}, {"ignored", "keep.local"}, {"commit", "committed.txt"},
	} {
		if err := os.WriteFile(filepath.Join(checkouts[entry.checkout].Root, entry.path), []byte("preserve\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	runGit(t, checkouts["staged"].Root, "add", "staged.txt")
	if err := os.Remove(filepath.Join(filepath.Dir(checkouts["unrecorded"].Root), agentWorktreeBaseFile)); err != nil {
		t.Fatal(err)
	}
	commitPath := checkouts["commit"].Root
	runGit(t, commitPath, "add", "committed.txt")
	runGit(t, commitPath, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "unpublished")
	runGit(t, repo, "worktree", "lock", "--reason", "operator lock", checkouts["manual"].Root)

	SweepSubagentWorktrees(t.Context(), checkouts["current"].Root, time.Now().Add(-24*time.Hour))
	for name, ws := range checkouts {
		_, err := os.Stat(ws.Root)
		if name == "old-clean" || name == "interrupted" {
			if !os.IsNotExist(err) {
				t.Errorf("expired %s checkout remains: %v", name, err)
			}
		} else if err != nil {
			t.Errorf("sweep did not preserve %s: %v", name, err)
		}
	}
}

func TestCancelledSubagentWorktreeAddRemovesOnlyItsRegistration(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses Unix Git and process cancellation")
	}
	repo := initGitRepo(t, map[string]string{"tracked.txt": "base\n"})
	other := filepath.Join(testkit.ResolvedTempDir(t), "other")
	runGit(t, repo, "worktree", "add", "--detach", "--lock", "--reason", "operator lock", other)
	registered := runGit(t, repo, "worktree", "list", "--porcelain")
	temp := testkit.ResolvedTempDir(t)
	t.Setenv("TMPDIR", temp)
	wrapper := filepath.Join(temp, "git-wrapper")
	// Model Git's early writes before the checkout or its .git pointer exists.
	// The wrapper then blocks so the real cancellation path kills it.
	script := `#!/bin/sh
set -eu
if [ "$5" = worktree ] && [ "$6" = add ]; then
    while [ "$1" != --reason ]; do shift; done
    reason=$2
    shift 2
    while [ "$1" != -- ]; do shift; done
    checkout=$2
    mkdir -p .git/worktrees/partial
    printf '%s\n' "$reason" > .git/worktrees/partial/locked
    printf '%s\n' "$checkout" > "${0%/*}/ready"
    exec sleep 300
fi
exec git "$@"
`
	if err := os.WriteFile(wrapper, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithTimeout(gitexec.WithExecutable(t.Context(), wrapper), 5*time.Second)
	defer stop()
	done := make(chan error, 1)
	go func() {
		_, err := prepareIsolatedWorkspace(ctx, repo, workspaceIsolationWorktree, "head")
		done <- err
	}()
	var checkout string
	for checkout == "" {
		select {
		case err := <-done:
			t.Fatalf("worktree add returned before partial registration: %v", err)
		case <-ctx.Done():
			t.Fatalf("worktree add never reached partial registration: %v", <-done)
		case <-time.After(10 * time.Millisecond):
			data, _ := os.ReadFile(filepath.Join(temp, "ready"))
			if line, ok := strings.CutSuffix(string(data), "\n"); ok {
				checkout = line
			}
		}
	}
	stop()
	if err := <-done; err == nil {
		t.Error("cancelled worktree add unexpectedly succeeded")
	}
	if _, err := os.Stat(filepath.Join(repo, ".git", "worktrees", "partial")); !os.IsNotExist(err) {
		t.Errorf("cancelled worktree registration remains: %v", err)
	}
	if _, err := os.Stat(filepath.Dir(checkout)); !os.IsNotExist(err) {
		t.Errorf("cancelled checkout metadata remains: %v", err)
	}
	if got := runGit(t, repo, "worktree", "list", "--porcelain"); got != registered {
		t.Errorf("worktree registrations changed:\n%s\nwant:\n%s", got, registered)
	}
}
