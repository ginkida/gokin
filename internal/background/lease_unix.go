//go:build !windows

package background

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
)

func acquireRegisteredWorktreeLease(admin string, shared bool) (*WorkerLease, error) {
	return openLeaseAt(filepath.Join(admin, worktreeLeaseFile), shared)
}

func lockWorkerFile(file *os.File, shared bool) error {
	mode := syscall.LOCK_EX
	if shared {
		mode = syscall.LOCK_SH
	}
	for {
		err := syscall.Flock(int(file.Fd()), mode|syscall.LOCK_NB)
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return ErrWorkerLeaseBusy
		}
		return err
	}
}

func unlockWorkerFile(file *os.File) error {
	for {
		err := syscall.Flock(int(file.Fd()), syscall.LOCK_UN)
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		return err
	}
}
