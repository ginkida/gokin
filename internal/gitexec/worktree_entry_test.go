package gitexec

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func fixtureGit(t *testing.T, cwd string, args ...string) string {
	t.Helper()
	output, err := RunWorktreeGit(t.Context(), cwd, args...)
	if err != nil {
		t.Fatalf("git %v in %s: %v", args, cwd, err)
	}
	return output
}

func makeWorktreeFixtureRepository(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0700); err != nil {
		t.Fatal(err)
	}
	fixtureGit(t, path, "init", "-qb", "main")
	if err := os.WriteFile(filepath.Join(path, "tracked"), []byte("fixture\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path, ".gitignore"), []byte("*.ignored\n"), 0600); err != nil {
		t.Fatal(err)
	}
	fixtureGit(t, path, "add", "tracked", ".gitignore")
	fixtureGit(t, path, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "base")
}

func TestResolveWorktreeEntryAuthority(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repo, unrelated := filepath.Join(root, "repo"), filepath.Join(root, "unrelated")
	makeWorktreeFixtureRepository(t, repo)
	makeWorktreeFixtureRepository(t, unrelated)
	managed := filepath.Join(repo, ".claude", "worktrees")
	if err := os.MkdirAll(managed, 0700); err != nil {
		t.Fatal(err)
	}
	manual := filepath.Join(root, "manual")
	first, second := filepath.Join(managed, "first"), filepath.Join(managed, "second")
	foreign := filepath.Join(managed, "foreign")
	fixtureGit(t, repo, "worktree", "add", "--detach", manual, "HEAD")
	fixtureGit(t, repo, "worktree", "add", "--detach", first, "HEAD")
	fixtureGit(t, repo, "worktree", "add", "--detach", second, "HEAD")
	fixtureGit(t, unrelated, "worktree", "add", "--detach", foreign, "HEAD")
	for _, tc := range []struct {
		name, launch, active, input, want string
	}{
		{"manual from source", repo, "", "../manual", manual},
		{"managed from source", repo, "", second, second},
		{"same repository switch", repo, first, "../second", second},
		{"manual from active checkout", repo, first, manual, ""},
		{"unrelated inside managed directory", repo, first, foreign, ""},
		{"unrelated at first entry", repo, "", foreign, ""},
		{"nonrepository launcher", root, "", first, ""},
		{"main checkout", repo, first, repo, ""},
		{"nonexistent", repo, first, "./absent", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ResolveWorktreeEntry(t.Context(), tc.launch, tc.active, tc.input)
			if tc.want == "" {
				if err == nil {
					t.Fatalf("accepted checkout %+v", got)
				}
			} else if err != nil || got.Path != tc.want || got.CommonDir != filepath.Join(repo, ".git") {
				t.Fatalf("entry = %+v, %v", got, err)
			}
		})
	}
	if runtime.GOOS != "windows" {
		alias := filepath.Join(managed, "alias")
		if err := os.Symlink(second, alias); err != nil {
			t.Fatal(err)
		}
		if _, err := ResolveWorktreeEntry(t.Context(), repo, first, alias); err == nil {
			t.Fatal("accepted a symlink as a worktree root")
		}
	}
}

func TestWorktreeRemovalReportsGitChangesWithoutRemovingThem(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repo, checkout := filepath.Join(root, "repo"), filepath.Join(root, "checkout")
	makeWorktreeFixtureRepository(t, repo)
	base := fixtureGit(t, repo, "rev-parse", "HEAD")
	fixtureGit(t, repo, "worktree", "add", "-qb", "fixture-checkout", checkout, base)
	common := filepath.Join(repo, ".git")
	fixtureGit(t, checkout, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "--allow-empty", "-qm", "extra")
	fixtureGit(t, checkout, "mv", "tracked", "renamed")
	for _, name := range []string{"untracked", "credential.ignored"} {
		if err := os.WriteFile(filepath.Join(checkout, name), []byte("fixture\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	result, err := RemoveUnchangedWorktree(t.Context(), checkout, common, base, "fixture-checkout")
	if err != nil || !result.Verified || result.Removed || !result.HeadChanged || result.BranchChanged ||
		result.Files != 2 || result.IgnoredFiles != 1 || result.ExtraCommits != 1 {
		t.Fatalf("worktree removal = %+v, %v", result, err)
	}
	if _, err := os.Stat(filepath.Join(checkout, "renamed")); err != nil {
		t.Fatal(err)
	}
	fixtureGit(t, checkout, "update-index", "--assume-unchanged", "renamed")
	result, err = RemoveUnchangedWorktree(t.Context(), checkout, common, base, "fixture-checkout")
	if err != nil || result.Verified || result.Removed || !result.IndexUnsafe {
		t.Fatalf("unsafe index removal = %+v, %v", result, err)
	}
}

func TestCreatedWorktreeRemovalMatchesCheckoutAndBranchHistory(t *testing.T) {
	for _, scenario := range []string{"clean", "recreated", "commit-reset", "locked"} {
		t.Run(scenario, func(t *testing.T) {
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			repo, checkout := filepath.Join(root, "repo"), filepath.Join(root, "checkout")
			makeWorktreeFixtureRepository(t, repo)
			base := fixtureGit(t, repo, "rev-parse", "HEAD")
			const branch = "worktree-fixture"
			fixtureGit(t, repo, "worktree", "add", "-qb", branch, checkout, base)
			owned, err := IdentifyCreatedWorktree(t.Context(), checkout, filepath.Join(repo, ".git"), base, branch)
			if err != nil {
				t.Fatal(err)
			}
			switch scenario {
			case "recreated":
				fixtureGit(t, repo, "worktree", "move", checkout, checkout+"-previous")
				fixtureGit(t, repo, "worktree", "add", "--detach", checkout, base)
			case "commit-reset":
				fixtureGit(t, checkout, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "--allow-empty", "-qm", "extra")
				fixtureGit(t, checkout, "reset", "--hard", base)
			case "locked":
				fixtureGit(t, repo, "worktree", "lock", checkout)
			}

			result, err := owned.Remove(t.Context())
			if scenario == "clean" {
				if err != nil || !result.Removed || !result.BranchRemoved {
					t.Fatalf("clean checkout removal = %+v, %v", result, err)
				}
				if _, err := os.Stat(checkout); !os.IsNotExist(err) {
					t.Fatalf("checkout remains: %v", err)
				}
				if branch := fixtureGit(t, repo, "branch", "--list", branch); branch != "" {
					t.Fatalf("creation branch remains: %s", branch)
				}
				if list := fixtureGit(t, repo, "worktree", "list", "--porcelain"); strings.Contains(list, "worktree "+checkout+"\n") {
					t.Fatalf("removed checkout still registered: %s", list)
				}
				return
			}
			if result.Removed || result.BranchRemoved {
				t.Fatalf("removed protected checkout: %+v, %v", result, err)
			}
			if _, err := os.Stat(filepath.Join(checkout, "tracked")); err != nil {
				t.Fatalf("protected checkout was changed: %v", err)
			}
		})
	}
}

func TestWorktreeDiscardApprovalTracksBytesIndexAndCommits(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repo, checkout := filepath.Join(root, "repo"), filepath.Join(root, "checkout")
	makeWorktreeFixtureRepository(t, repo)
	base := fixtureGit(t, repo, "rev-parse", "HEAD")
	const branch = "worktree-discard-fixture"
	fixtureGit(t, repo, "worktree", "add", "-qb", branch, checkout, base)
	owned, err := IdentifyCreatedWorktree(t.Context(), checkout, filepath.Join(repo, ".git"), base, branch)
	if err != nil {
		t.Fatal(err)
	}
	write := func(name, contents string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(checkout, name), []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	fixtureGit(t, checkout, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "--allow-empty", "-qm", "extra")
	write("tracked", "before\n")
	fixtureGit(t, checkout, "add", "tracked")
	write("tracked", "live\n")
	write("untracked", "first\n")
	write("data.ignored", "ignored\n")

	preview, err := owned.PreviewDiscard(t.Context())
	if err != nil || preview.Summary.Files != 2 || preview.Summary.IgnoredFiles != 1 || preview.Summary.ExtraCommits != 1 {
		t.Fatalf("preview = %+v, %v", preview, err)
	}
	current := func() bool { return true }
	write("untracked", "other\n") // Same status, path and length.
	if result, err := owned.RemoveDiscarded(t.Context(), preview, current); err == nil || result.Removed {
		t.Fatalf("discard accepted stale file bytes: %+v, %v", result, err)
	}
	write("untracked", "first\n")
	write("tracked", "staged\n")
	fixtureGit(t, checkout, "add", "tracked")
	write("tracked", "live\n")
	if result, err := owned.RemoveDiscarded(t.Context(), preview, current); err == nil || result.Removed {
		t.Fatalf("discard accepted a different index: %+v, %v", result, err)
	}
	preview, err = owned.PreviewDiscard(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if result, err := owned.RemoveDiscarded(t.Context(), preview, func() bool { return false }); err == nil || result.Removed {
		t.Fatalf("discard accepted revoked approval: %+v, %v", result, err)
	}
	result, err := owned.RemoveDiscarded(t.Context(), preview, current)
	if err != nil || !result.Removed || !result.BranchRemoved || result.ExtraCommits != 1 {
		t.Fatalf("approved discard = %+v, %v", result, err)
	}
	if _, err := os.Stat(checkout); !os.IsNotExist(err) {
		t.Fatalf("checkout remains: %v", err)
	}
	if head := fixtureGit(t, repo, "rev-parse", "HEAD"); head != base {
		t.Fatalf("launch HEAD changed to %s", head)
	}
}

func TestWorktreeDiscardPreservesAlternateBranch(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repo, checkout := filepath.Join(root, "repo"), filepath.Join(root, "checkout")
	makeWorktreeFixtureRepository(t, repo)
	base := fixtureGit(t, repo, "rev-parse", "HEAD")
	const branch = "worktree-creation"
	fixtureGit(t, repo, "worktree", "add", "-qb", branch, checkout, base)
	owned, err := IdentifyCreatedWorktree(t.Context(), checkout, filepath.Join(repo, ".git"), base, branch)
	if err != nil {
		t.Fatal(err)
	}
	commit := func(message string) {
		t.Helper()
		fixtureGit(t, checkout, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "--allow-empty", "-qm", message)
	}
	commit("creation branch only")
	fixtureGit(t, checkout, "switch", "-qc", "retained", base)
	commit("retained commit")
	retained := fixtureGit(t, checkout, "rev-parse", "HEAD")
	if result, _ := owned.Remove(t.Context()); result.Removed {
		t.Fatal("clean-only removal accepted an alternate branch")
	}
	preview, err := owned.PreviewDiscard(t.Context())
	if err != nil || preview.RetainedBranch != "retained" || preview.Summary.ExtraCommits != 1 {
		t.Fatalf("alternate branch preview = %+v, %v", preview, err)
	}
	approval := func() bool { return true }
	fixtureGit(t, checkout, "switch", "-qc", "another-retained", retained)
	if result, err := owned.RemoveDiscarded(t.Context(), preview, approval); err == nil || result.Removed {
		t.Fatal("discard accepted a different branch at the same commit")
	}
	preview, err = owned.PreviewDiscard(t.Context())
	if err != nil || preview.RetainedBranch != "another-retained" {
		t.Fatalf("changed alternate branch preview = %+v, %v", preview, err)
	}
	result, err := owned.RemoveDiscarded(t.Context(), preview, approval)
	if err != nil || !result.Removed || !result.BranchRemoved || result.ExtraCommits != 1 {
		t.Fatalf("approved alternate discard = %+v, %v", result, err)
	}
	for _, ref := range []string{"retained", "another-retained"} {
		if current := fixtureGit(t, repo, "rev-parse", "refs/heads/"+ref); current != retained {
			t.Fatalf("retained branch %s moved to %s", ref, current)
		}
	}
	if refs := fixtureGit(t, repo, "branch", "--list", branch); refs != "" {
		t.Fatalf("creation branch remains: %s", refs)
	}
}
