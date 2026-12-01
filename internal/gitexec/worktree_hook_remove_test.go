package gitexec

import (
	"os"
	"path/filepath"
	"testing"
)

func TestHookWorktreeGitRemovalPreservesBranches(t *testing.T) {
	for _, scenario := range []string{"clean", "detached", "dirty", "switched branch", "locked"} {
		t.Run(scenario, func(t *testing.T) {
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			repo, path := filepath.Join(root, "repo"), filepath.Join(root, "checkout")
			makeWorktreeFixtureRepository(t, repo)
			if scenario == "detached" {
				fixtureGit(t, repo, "worktree", "add", "--detach", path)
			} else {
				fixtureGit(t, repo, "worktree", "add", "-qb", "hook-branch", path)
			}
			worktree, err := IdentifyHookWorktreeRemoval(t.Context(), path)
			if err != nil {
				t.Fatal(err)
			}
			if state, err := worktree.Inspect(t.Context()); err != nil || !state.Clean() {
				t.Fatalf("initial checkout = %+v, %v", state, err)
			}
			var approved *HookWorktreeDiscard
			switch scenario {
			case "dirty", "switched branch":
				if scenario == "switched branch" {
					fixtureGit(t, path, "switch", "-qc", "other-branch")
				}
				fixtureGit(t, path, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "--allow-empty", "-qm", "retained commit")
				write := func(contents string) {
					t.Helper()
					if err := os.WriteFile(filepath.Join(path, "file.ignored"), []byte(contents), 0600); err != nil {
						t.Fatal(err)
					}
				}
				write("first")
				if _, err := worktree.Remove(t.Context(), nil); err == nil {
					t.Fatal("dirty worktree was eligible for automatic removal")
				}
				preview, err := worktree.PreviewDiscard(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				write("other")
				if _, err := worktree.Remove(t.Context(), &preview); err == nil {
					t.Fatal("removal accepted changed ignored file bytes")
				}
				preview, err = worktree.PreviewDiscard(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				approved = &preview
			case "locked":
				fixtureGit(t, repo, "worktree", "lock", path)
				if _, err := worktree.Remove(t.Context(), nil); err == nil {
					t.Fatal("locked checkout was removed")
				}
				return
			}
			refs := fixtureGit(t, repo, "for-each-ref", "--format=%(refname) %(objectname)", "refs/heads/")
			if _, err := worktree.Remove(t.Context(), approved); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Lstat(path); !os.IsNotExist(err) {
				t.Fatalf("checkout remains: %v", err)
			}
			if current := fixtureGit(t, repo, "for-each-ref", "--format=%(refname) %(objectname)", "refs/heads/"); current != refs {
				t.Fatalf("removal changed branch refs: %s → %s", refs, current)
			}
		})
	}
}
