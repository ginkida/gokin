package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"gokin/internal/claudesources"
	"gokin/internal/testkit"
)

func TestReopenNamedWorktreeRefreshesOnlyEligibleCheckouts(t *testing.T) {
	root := testkit.ResolvedTempDir(t)
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(root, "user-settings"))
	git := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(cmd.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	write := func(dir, name, text string) {
		t.Helper()
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	commit := func(dir, note string) string {
		t.Helper()
		git(dir, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "--allow-empty", "-qm", note)
		return git(dir, "rev-parse", "HEAD")
	}
	seed := filepath.Join(root, "seed")
	if err := os.Mkdir(seed, 0700); err != nil {
		t.Fatal(err)
	}
	git(seed, "init", "-qb", "main")
	write(seed, ".gitignore", "*.local\n.claude/settings.local.json\n")
	write(seed, ".gitattributes", "new.txt filter=fixture\n")
	write(seed, "tracked.txt", "old base")
	git(seed, "add", ".")
	old := commit(seed, "base")
	remote := filepath.Join(root, "origin.git")
	main := filepath.Join(root, "main")
	git(root, "clone", "--bare", seed, remote)
	git(root, "clone", remote, main)
	git(main, "remote", "add", "publication", remote)
	git(main, "fetch", "origin")
	paths := map[string]string{}
	for _, name := range []string{"clean", "untracked", "staged", "unique", "detached", "feature-base", "sandbox", "project-sandbox", "merged", "upstream-live", "collision", "ignored-index", "forged"} {
		checkout, err := launchWorktree(t.Context(), main, name, "fresh", false)
		if err != nil {
			t.Fatal(err)
		}
		paths[name] = checkout
	}
	write(paths["untracked"], "child.txt", "preserve untracked")
	write(paths["staged"], "tracked.txt", "preserve staged")
	git(paths["staged"], "add", "tracked.txt")
	unique := commit(paths["unique"], "unique work")
	git(paths["detached"], "checkout", "--detach", old)
	write(paths["project-sandbox"], ".claude/settings.local.json", `{"sandbox":{"enabled":true}}`)
	write(paths["ignored-index"], "tracked.txt", "preserve assumed unchanged")
	git(paths["ignored-index"], "update-index", "--assume-unchanged", "tracked.txt")
	write(paths["collision"], "incoming.local", "keep ignored collision")
	merged := commit(paths["merged"], "merged work")
	git(paths["merged"], "push", "-u", "publication", "HEAD:refs/heads/published")
	git(paths["upstream-live"], "reset", "--soft", merged)
	git(paths["upstream-live"], "push", "-u", "origin", "HEAD:refs/heads/keep-published")
	git(paths["forged"], "checkout", "-b", "unrelated-checkout")
	git(seed, "fetch", remote, "refs/heads/published")
	git(seed, "merge", "--ff-only", "FETCH_HEAD")
	write(seed, "new.txt", "new base file")
	write(seed, "incoming.local", "upstream tracked file")
	git(seed, "add", "new.txt")
	git(seed, "add", "-f", "incoming.local")
	new := commit(seed, "incoming")
	git(seed, "push", remote, "HEAD:refs/heads/main", ":refs/heads/published")
	git(main, "fetch", "--prune", "origin")

	marker := filepath.Join(root, "filter-ran")
	git(main, "config", "filter.fixture.smudge", fmt.Sprintf("touch %q", marker))
	git(main, "config", "filter.fixture.required", "true")
	postMerge := filepath.Join(main, ".git", "hooks", "post-merge")
	if err := os.WriteFile(postMerge, []byte(fmt.Sprintf("#!/bin/sh\ntouch %q\n", marker)), 0700); err != nil {
		t.Fatal(err)
	}
	check := func(name string, mode claudesources.WorktreeBaseRef, preserve bool, want string) {
		t.Helper()
		path, err := launchWorktree(t.Context(), main, name, mode, preserve)
		if err != nil || path != paths[name] {
			t.Fatalf("%s reuse path=%q err=%v", name, path, err)
		}
		if got := git(path, "rev-parse", "HEAD"); got != want {
			t.Fatalf("%s reused tip=%s want %s", name, got, want)
		}
	}
	for _, name := range []string{"clean", "merged"} {
		check(name, "fresh", false, new)
	}
	for _, name := range []string{"untracked", "staged", "detached", "project-sandbox", "collision", "ignored-index", "forged"} {
		check(name, "fresh", false, old)
	}
	check("feature-base", "head", false, old)
	check("sandbox", "fresh", true, old)
	check("unique", "fresh", false, unique)
	check("upstream-live", "fresh", false, merged)
	if got, err := os.ReadFile(filepath.Join(paths["clean"], "new.txt")); err != nil || string(got) != "new base file" {
		t.Fatalf("clean worktree file=%q err=%v", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(paths["collision"], "incoming.local")); err != nil || string(got) != "keep ignored collision" {
		t.Fatalf("ignored collision file=%q err=%v", got, err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("checkout executed a repository filter or hook: %v", err)
	}
	newer := commit(seed, "second incoming")
	git(seed, "push", remote, "HEAD:refs/heads/main")
	git(main, "fetch", "origin")
	check("clean", "fresh", false, newer)
	rewrite, err := launchWorktree(t.Context(), main, "rewritten-default", "fresh", false)
	if err != nil {
		t.Fatal(err)
	}
	paths["rewritten-default"] = rewrite
	git(seed, "push", "--force", remote, old+":refs/heads/main")
	git(main, "fetch", "origin")
	check("rewritten-default", "fresh", false, old)
	if _, err := os.Stat(filepath.Join(rewrite, "new.txt")); !os.IsNotExist(err) {
		t.Fatalf("file removed by the rewritten base remains: %v", err)
	}
	git(seed, "push", remote, "HEAD:refs/heads/main")
	git(main, "fetch", "origin")
	check("rewritten-default", "fresh", false, newer)
	if got := git(main, "rev-parse", "HEAD"); got != old {
		t.Fatalf("main tip moved: %s", got)
	}
}
