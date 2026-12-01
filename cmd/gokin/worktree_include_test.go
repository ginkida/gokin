package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestLaunchWorktreeIncludesOnlySelectedIgnoredFiles(t *testing.T) {
	root := t.TempDir()
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	git := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	write := func(name, content string) {
		t.Helper()
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	git(root, "init", "-qb", "main")
	write(".gitignore", ".env*\nvendor/\n*.secret\nlinks/\n")
	write("tracked.txt", "tracked base")
	git(root, "add", ".gitignore", "tracked.txt")
	git(root, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "base")
	for _, path := range []string{".env", ".env-deny", ".env-local", "vendor/first.secret",
		"vendor/nested/first.secret", "vendor/nested/second.secret", "outer/first.secret",
		"links/local.secret", "visible.txt", "name\nwith newline.secret"} {
		write(path, path)
	}
	write("tracked.txt", "uncommitted")
	write(".worktreeinclude", ".env*\n!.env-deny\n**/first.secret\nvendor/nested/second.secret\nlinks/\ntracked.txt\nvisible.txt\nname*.secret\n")
	if err := os.Symlink("../.env", filepath.Join(root, "links", "direct")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.WriteFile(outside, []byte("outside"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "links", "outside")); err != nil {
		t.Fatal(err)
	}

	check := func(tree, name, want string) {
		t.Helper()
		path := filepath.Join(tree, filepath.FromSlash(name))
		if want == "" {
			if _, err := os.Lstat(path); !os.IsNotExist(err) {
				t.Fatalf("%q should be absent: %v", name, err)
			}
			return
		}
		got, err := os.ReadFile(path)
		if err != nil || string(got) != want {
			t.Fatalf("%q = %q, err=%v, want %q", name, got, err, want)
		}
	}
	tree, err := launchWorktree(t.Context(), filepath.Join(root, "outer"), "include", "head", false)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{".env", ".env-local", "outer/first.secret", "vendor/first.secret",
		"vendor/nested/first.secret", "vendor/nested/second.secret", "links/local.secret", "name\nwith newline.secret"} {
		check(tree, name, name)
	}
	check(tree, "tracked.txt", "tracked base")
	for _, name := range []string{".env-deny", "visible.txt", "links/direct", "links/outside"} {
		check(tree, name, "")
	}
	write(".env", "changed source")
	if _, err := launchWorktree(t.Context(), root, "include", "head", false); err != nil {
		t.Fatal(err)
	}
	check(tree, ".env", ".env")

	write(".worktreeinclude", "**/first.secret\n")
	glob, err := launchWorktree(t.Context(), root, "glob", "head", false)
	if err != nil {
		t.Fatal(err)
	}
	check(glob, "outer/first.secret", "outer/first.secret")
	check(glob, "vendor/first.secret", "")
	check(glob, "vendor/nested/first.secret", "")

	write(".worktreeinclude", ".env-main\n")
	write(".env-main", "main marker")
	if err := os.WriteFile(filepath.Join(glob, ".worktreeinclude"), []byte(".env-linked\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(glob, ".env-linked"), []byte("linked marker"), 0600); err != nil {
		t.Fatal(err)
	}
	fromLinked, err := launchWorktree(t.Context(), glob, "from-linked", "head", false)
	if err != nil {
		t.Fatal(err)
	}
	check(fromLinked, ".env-main", "main marker")
	check(fromLinked, ".env-linked", "")
}
