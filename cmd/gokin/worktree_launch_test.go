package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestNormalizeWorktreeArgs(t *testing.T) {
	args := []string{"-w", "feature/one", "--worktree", "--print", "--worktree=another", "--", "-w", "literal"}
	want := []string{"--worktree=feature/one", "--worktree=", "--print", "--worktree=another", "--", "-w", "literal"}
	if got := normalizeWorktreeArgs(args); !slices.Equal(got, want) {
		t.Fatalf("normalized arguments %q, want %q", got, want)
	}
}

func TestLaunchWorktreeUsesRemoteBaseAndIsolatedCheckout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses Unix Git and shell filter")
	}
	if _, err := os.Stat("/usr/bin/git"); err != nil {
		t.Skip("standard Git is unavailable")
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	git := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("/usr/bin/git", args...)
		cmd.Dir = dir
		cmd.Env = []string{"PATH=/usr/bin:/bin", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull}
		out, err := cmd.Output()
		if err != nil {
			if failure, ok := err.(*exec.ExitError); ok {
				t.Fatalf("git %q: %v: %s", args, err, failure.Stderr)
			}
			t.Fatalf("git %q: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	put := func(path, content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	tracked := filepath.Join(root, "tracked.txt")
	git(root, "init", "-qb", "main")
	put(tracked, "main\n")
	put(filepath.Join(root, ".gitattributes"), "tracked.txt filter=fixture\n")
	git(root, "add", "--", "tracked.txt", ".gitattributes")
	git(root, "-c", "user.name=Test", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "main")
	main := git(root, "rev-parse", "HEAD")
	git(root, "checkout", "-qb", "topic")
	put(tracked, "topic\n")
	git(root, "-c", "user.name=Test", "-c", "user.email=fixture@example.invalid", "commit", "-qam", "topic")
	git(root, "update-ref", "refs/remotes/origin/main", main)
	git(root, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main")
	put(tracked, "local changes\n")
	git(root, "add", "tracked.txt")
	git(root, "config", "filter.fixture.smudge", "touch filter-ran; cat")
	git(root, "config", "filter.fixture.required", "true")

	index, err := os.ReadFile(filepath.Join(root, ".git", "index"))
	if err != nil {
		t.Fatal(err)
	}
	path, err := launchWorktree(t.Context(), root, "feature/one", "", false)
	if err != nil {
		t.Fatal(err)
	}
	if expected := filepath.Join(root, ".claude", "worktrees", "feature+one"); path != expected {
		t.Fatalf("created at %s, want %s", path, expected)
	}
	if head := git(path, "rev-parse", "HEAD"); head != main || git(path, "branch", "--show-current") != "worktree-feature+one" {
		t.Fatalf("worktree points to unexpected HEAD %s", head)
	}
	if got, err := os.ReadFile(filepath.Join(path, "tracked.txt")); err != nil || string(got) != "main\n" {
		t.Fatalf("worktree file %q: %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(path, "filter-ran")); !os.IsNotExist(err) {
		t.Fatalf("unexpected smudge hook side effect: %v", err)
	}
	if current, err := os.ReadFile(filepath.Join(root, ".git", "index")); err != nil || !slices.Equal(current, index) {
		t.Fatalf("source index changed: %v", err)
	}
	put(filepath.Join(path, "tracked.txt"), "preserve this change\n")
	if reused, err := launchWorktree(t.Context(), root, "feature/one", "", false); err != nil || reused != path {
		t.Fatalf("reuse got %q: %v", reused, err)
	}
	if got, err := os.ReadFile(filepath.Join(path, "tracked.txt")); err != nil || string(got) != "preserve this change\n" {
		t.Fatalf("relaunch reset edited file %q: %v", got, err)
	}
	if _, err := launchWorktree(t.Context(), root, "../unsafe", "", false); err == nil {
		t.Fatal("accepted traversal")
	}
	link := filepath.Join(root, ".claude", "worktrees", "linked")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if _, err := launchWorktree(t.Context(), root, "linked", "", false); err == nil {
		t.Fatal("accepted a symlink at the checkout destination")
	}
	remote := filepath.Join(t.TempDir(), "origin.git")
	git(root, "init", "--bare", remote)
	git(root, "push", remote, "topic:refs/pull/12/head", "main:refs/merge-requests/13/head",
		"topic:refs/pull/14/head", "main:refs/merge-requests/14/head", "main:refs/merge-requests/16/head")
	git(root, "remote", "add", "origin", remote)
	put(filepath.Join(root, ".git", "FETCH_HEAD"), "sentinel\n")
	for _, example := range []struct{ selector, name, base string }{
		{"https://github.com/other/repo/pull/12", "pr-12", git(root, "rev-parse", "topic")},
		{"https://gitlab.com/group/subgroup/repo/-/merge_requests/13", "pr-13", main},
		{"#16", "pr-16", main},
	} {
		checkout, err := launchWorktree(t.Context(), root, example.selector, "", false)
		if err != nil {
			t.Fatalf("%s: %v", example.selector, err)
		}
		if filepath.Base(checkout) != example.name || git(checkout, "rev-parse", "HEAD") != example.base {
			t.Fatalf("unexpected checkout %q for %s", checkout, example.selector)
		}
	}
	for _, selector := range []string{"#14", "https://github.com/a/b/pull/14", "https://gitlab.com/a/b/-/merge_requests/14", "#15", "#0", "https://example.invalid/repo/issues/13"} {
		if _, err := launchWorktree(t.Context(), root, selector, "", false); err == nil {
			t.Fatalf("unexpected acceptance of %s", selector)
		}
	}
	for _, name := range []string{"pr-14", "pr-15"} {
		if _, err := os.Stat(filepath.Join(managedWorktreeDir(filepath.Join(root, ".git")), name)); !os.IsNotExist(err) {
			t.Fatalf("worktree %s was created despite a failed fetch", name)
		}
	}
	if data, err := os.ReadFile(filepath.Join(root, ".git", "FETCH_HEAD")); err != nil || string(data) != "sentinel\n" {
		t.Fatalf("source FETCH_HEAD changed: %q, %v", data, err)
	}

}
