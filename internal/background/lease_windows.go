//go:build windows

package background

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"

	"gokin/internal/securefs"
)

// Git for Windows removes the administrative directory while this lease is
// held. An open handle inside that directory can block the deletion.
func acquireRegisteredWorktreeLease(admin string, shared bool) (*WorkerLease, error) {
	worktrees := filepath.Dir(admin)
	if !filepath.IsAbs(admin) || !strings.EqualFold(filepath.Base(worktrees), "worktrees") {
		return nil, fmt.Errorf("invalid Git worktree administrative directory")
	}
	common := filepath.Dir(worktrees)
	root, err := securefs.OpenCanonicalRoot(common)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	const location = "gokin-worktree-leases"
	if err := root.Mkdir(location, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	dir := filepath.Join(common, location)
	if err := securefs.EnsurePrivateDir(dir); err != nil {
		return nil, err
	}
	key := sha256.Sum256([]byte(strings.ToUpper(filepath.Base(admin))))
	lease, err := openLeaseAt(filepath.Join(dir, fmt.Sprintf("%x.lease", key)), shared)
	if err != nil {
		return nil, err
	}
	// A checkout opened by an older Gokin may still hold the original lock.
	// Probe an existing legacy file without leaving a handle inside admin.
	if err := probeLegacyWorktreeLease(admin, shared); err != nil {
		_ = lease.Release()
		return nil, err
	}
	return lease, nil
}

func probeLegacyWorktreeLease(admin string, shared bool) error {
	file, err := securefs.OpenPrivateReadWriteExisting(filepath.Join(admin, worktreeLeaseFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	lease, err := lockOpenLease(file, shared)
	if err != nil {
		return err
	}
	return lease.Release()
}

func lockWorkerFile(file *os.File, shared bool) error {
	overlapped := new(windows.Overlapped)
	flags := uint32(windows.LOCKFILE_FAIL_IMMEDIATELY)
	if !shared {
		flags |= windows.LOCKFILE_EXCLUSIVE_LOCK
	}
	err := windows.LockFileEx(
		windows.Handle(file.Fd()),
		flags,
		0, 1, 0, overlapped,
	)
	if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		return ErrWorkerLeaseBusy
	}
	return err
}

func unlockWorkerFile(file *os.File) error {
	return windows.UnlockFileEx(windows.Handle(file.Fd()), 0, 1, 0, new(windows.Overlapped))
}
