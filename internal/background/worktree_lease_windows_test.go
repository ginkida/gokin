//go:build windows

package background

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"gokin/internal/gitexec"
)

func TestWindowsWorktreeLeaseSurvivesCheckoutRemoval(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repo, checkout := filepath.Join(root, "repo"), filepath.Join(root, "checkout")
	if err := os.Mkdir(repo, 0700); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("init", "-qb", "main")
	git("-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "--allow-empty", "-qm", "base")
	git("worktree", "add", "--detach", "--", checkout)
	admin, _, err := gitexec.LinkedWorktreeDirectories(checkout)
	if err != nil {
		t.Fatal(err)
	}
	shared, err := AcquireForegroundWorktreeLease(admin)
	if err != nil {
		t.Fatal(err)
	}
	defer shared.Release()
	second, err := AcquireForegroundWorktreeLease(admin)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Release()
	if blocked, err := AcquireWorktreeLease(admin); !errors.Is(err, ErrWorkerLeaseBusy) {
		_ = blocked.Release()
		t.Fatalf("exclusive acquisition while shared: %v", err)
	}
	if err := errors.Join(second.Release(), shared.Release()); err != nil {
		t.Fatal(err)
	}
	lease, err := AcquireWorktreeLease(admin)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Release()
	git("worktree", "remove", "--", checkout)
	for _, path := range []string{checkout, admin} {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("worktree removal left %s: %v", path, err)
		}
	}
	if blocked, err := AcquireForegroundWorktreeLease(admin); !errors.Is(err, ErrWorkerLeaseBusy) {
		_ = blocked.Release()
		t.Fatalf("lease did not survive Git removal: %v", err)
	}
}

func TestWindowsWorktreeLeaseChecksExistingLegacyLock(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	admin := filepath.Join(root, ".git", "worktrees", "checkout")
	if err := os.MkdirAll(admin, 0700); err != nil {
		t.Fatal(err)
	}
	legacy, err := openLeaseAt(filepath.Join(admin, worktreeLeaseFile), false)
	if err != nil {
		t.Fatal(err)
	}
	defer legacy.Release()
	if blocked, err := AcquireForegroundWorktreeLease(admin); !errors.Is(err, ErrWorkerLeaseBusy) {
		_ = blocked.Release()
		t.Fatalf("legacy holder was ignored: %v", err)
	}
	if err := legacy.Release(); err != nil {
		t.Fatal(err)
	}
	lease, err := AcquireWorktreeLease(admin)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Release()
	if err := os.Remove(filepath.Join(admin, worktreeLeaseFile)); err != nil {
		t.Fatalf("legacy lock probe kept an administrative handle open: %v", err)
	}
}
