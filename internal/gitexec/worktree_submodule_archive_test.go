package gitexec

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestSubmoduleArchiveRollsBackAfterGitRemovalError(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	common := filepath.Join(root, ".git")
	admin := filepath.Join(common, "worktrees", "checkout")
	modules := filepath.Join(admin, "modules")
	checkout := filepath.Join(root, "checkout")
	for _, path := range []string{modules, checkout} {
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	ref := filepath.Join(modules, "local-ref")
	if err := os.WriteFile(ref, []byte("private\n"), 0600); err != nil {
		t.Fatal(err)
	}
	refuse := errors.New("Git refused removal")
	var called bool
	run := func(args ...string) (string, error) {
		if args[0] == "status" {
			return "", nil
		}
		called = true
		if _, err := os.Lstat(modules); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("submodule data was still in the directory Git removes: %v", err)
		}
		return "", refuse
	}
	archive, err := removeInspectedCheckout(t.Context(), run, RegisteredWorktree{Path: checkout, AdminDir: admin, CommonDir: common}, false, true)
	if !called || !errors.Is(err, refuse) || archive != "" {
		t.Fatalf("rollback = %q, %v (Git called: %t)", archive, err, called)
	}
	if data, err := os.ReadFile(ref); err != nil || string(data) != "private\n" {
		t.Fatalf("submodule data was not restored: %q, %v", data, err)
	}
	if entries, err := os.ReadDir(filepath.Join(common, submoduleRecoveryDir)); err != nil || len(entries) != 0 {
		t.Fatalf("stale recovery entry after successful rollback: %v, %v", entries, err)
	}
}
