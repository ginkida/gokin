//go:build !windows

package gitexec

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRefreshNamedWorktreeRunsNoRepositoryPrograms(t *testing.T) {
	f := newGitFixture(t)
	f.write(filepath.Join(f.home, ".gitconfig"), "[protocol \"file\"]\n\tallow = always\n")
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	lib, remote, main := filepath.Join(root, "lib"), filepath.Join(root, "origin.git"), filepath.Join(root, "main")
	if err := os.Mkdir(lib, 0o700); err != nil {
		t.Fatal(err)
	}
	f.init(lib)
	f.git(f.repo, "submodule", "add", "-q", lib, "lib")
	f.git(f.repo, "commit", "-qm", "submodule")
	f.git(root, "clone", "-q", "--bare", f.repo, remote)
	f.git(root, "clone", "-q", remote, main)
	common := filepath.Join(main, ".git")
	worktree := filepath.Join(main, ".claude", "worktrees", "x")
	if err := os.MkdirAll(filepath.Join(common, "info"), 0o700); err != nil {
		t.Fatal(err)
	}
	f.write(filepath.Join(common, "info", "exclude"), ".claude\n")
	f.git(main, "worktree", "add", "-q", "-b", "worktree-x", worktree)
	f.git(worktree, "submodule", "update", "-q", "--init")
	tip, err := RunWorktreeGit(t.Context(), main, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if err := RecordWorktreeRefreshBase(worktree, common, "worktree-x", strings.TrimSpace(tip)); err != nil {
		t.Fatal(err)
	}
	f.write(filepath.Join(f.repo, "a.txt"), "two\n")
	f.git(f.repo, "commit", "-qam", "two")
	f.git(f.repo, "push", "-q", remote, "HEAD")
	f.git(main, "fetch", "-q", "origin")

	f.git(filepath.Join(worktree, "lib"), "config", "core.fsmonitor", "touch '"+f.marker+"'; true")
	f.plainRunsProgram(worktree, "status", "--ignore-submodules=none")
	f.git(main, "config", "hook.x.command", "touch '"+f.marker+"'")
	for _, event := range []string{"post-merge", "reference-transaction", "post-index-change", "post-checkout"} {
		f.git(main, "config", "--add", "hook.x.event", event)
	}
	f.git(main, "config", "hook.jobs", "2")
	_ = os.Remove(f.marker)
	edited := filepath.Join(worktree, "lib", "a.txt")
	f.write(edited, "edited\n")
	if err := RefreshNamedWorktree(t.Context(), worktree, common, "worktree-x"); err != nil {
		t.Fatal(err)
	}
	if body, err := os.ReadFile(filepath.Join(worktree, "a.txt")); err != nil || string(body) != "one\n" {
		t.Errorf("a worktree with an edited submodule was refreshed: %q, %v", body, err)
	}
	f.write(edited, "one\n")
	if err := RefreshNamedWorktree(t.Context(), worktree, common, "worktree-x"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(f.marker); err == nil {
		t.Error("the refresh ran a program from the repository")
	}
	if body, err := os.ReadFile(filepath.Join(worktree, "a.txt")); err != nil || string(body) != "two\n" {
		t.Errorf("the worktree was not refreshed: %q, %v", body, err)
	}
}

func TestDirtySubmodulesIgnoresAnInheritedRepository(t *testing.T) {
	f := newGitFixture(t)
	nested := filepath.Join(f.repo, "n")
	if err := os.Mkdir(nested, 0o700); err != nil {
		t.Fatal(err)
	}
	f.init(nested)
	f.git(f.repo, "add", "n")
	f.git(f.repo, "commit", "-qm", "gitlink")
	f.write(filepath.Join(nested, "a.txt"), "edited\n")
	t.Setenv("GIT_DIR", filepath.Join(f.repo, ".git"))
	t.Setenv("GIT_WORK_TREE", f.repo)
	if got, err := DirtySubmodules(t.Context(), f.repo); err != nil || len(got) != 1 {
		t.Errorf("DirtySubmodules = %q, %v", got, err)
	}
}

// Its name cannot be passed with -c, which matters only where Git merges.
func TestMergeDriverWithAnEqualsSignStopsOnlyApply(t *testing.T) {
	f := newGitFixture(t)
	f.git(f.repo, "config", "merge.format=v1.driver", "true")
	if out, err := f.secured(f.repo, "status", "--short"); err != nil {
		t.Errorf("status: %v\n%s", err, out)
	}
	cmd := CommandContext(t.Context(), "apply", "--3way", "a.patch")
	cmd.Dir = f.repo
	if out, err := f.secured(f.repo, "apply", "--numstat", os.DevNull); err != nil && strings.Contains(out, "unsupported") {
		t.Errorf("direct apply: %v\n%s", err, out)
	}
	if err := SecureUnattended(t.Context(), cmd); err == nil {
		t.Error("apply was allowed with a merge driver that cannot be switched off")
	}
}
