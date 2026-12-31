package fileutil

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
)

// ErrAtomicWriteCommitUncertain means the atomic replace already made the new
// target visible, but syncing the parent directory failed. Callers must not
// assume the old contents remain or safely repeat an externally-visible action.
var ErrAtomicWriteCommitUncertain = errors.New("atomic write commit is visible but durability is uncertain")

type atomicWriteCommitUncertainError struct {
	err error
}

func (e *atomicWriteCommitUncertainError) Error() string { return e.err.Error() }
func (e *atomicWriteCommitUncertainError) Unwrap() error { return e.err }
func (e *atomicWriteCommitUncertainError) Is(target error) bool {
	return target == ErrAtomicWriteCommitUncertain
}

// AtomicWrite writes data to a file atomically using a tmp file + rename pattern.
// This prevents a partially-written target if the process is interrupted. The
// file is written to a temporary file in the same directory, its contents and
// mode are synced, then it atomically replaces the target. On POSIX systems the
// parent directory is synced after the rename so the new directory entry is
// durable across a power loss as well.
func AtomicWrite(path string, data []byte, perm os.FileMode) error {
	return atomicWrite(path, data, perm, systemAtomicWriteOps())
}

// AtomicWriteStream writes to a private temporary file and replaces the
// destination only after write succeeds and the context is still active.
func AtomicWriteStream(ctx context.Context, path string, perm os.FileMode, write func(io.Writer) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	ops := systemAtomicWriteOps()
	replace := ops.replace
	ops.replace = func(from, to string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return replace(from, to)
	}
	return writeAtomicFile(path, perm, ops, write)
}

type atomicWriteOps struct {
	chmod      func(*os.File, os.FileMode) error
	syncFile   func(*os.File) error
	replace    func(string, string) error
	syncParent func(string) error
	createTemp func(string) (*os.File, error)
	removeTemp func(string) error
}

func systemAtomicWriteOps() atomicWriteOps {
	return atomicWriteOps{
		chmod: func(file *os.File, mode os.FileMode) error {
			return file.Chmod(mode)
		},
		syncFile: func(file *os.File) error {
			return file.Sync()
		},
		replace:    replaceAtomic,
		syncParent: syncParentDir,
		createTemp: func(dir string) (*os.File, error) {
			return os.CreateTemp(dir, ".gokin-*.tmp")
		},
		removeTemp: os.Remove,
	}
}

// AtomicWriteInRoot replaces a file relative to an already opened directory.
// beforeReplace can reject a stale update just before the rename.
func AtomicWriteInRoot(root *os.Root, name string, data []byte, perm os.FileMode, beforeReplace func() error) error {
	if name == "." || !filepath.IsLocal(name) || filepath.Base(name) != name {
		return fmt.Errorf("expected a filename within the open directory")
	}
	ops := systemAtomicWriteOps()
	ops.createTemp = func(string) (*os.File, error) {
		return root.OpenFile(".gokin-"+rand.Text()+".tmp", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	}
	ops.removeTemp = func(path string) error {
		return root.Remove(filepath.Base(path))
	}
	ops.replace = func(from, to string) error {
		if err := beforeReplace(); err != nil {
			return err
		}
		return root.Rename(filepath.Base(from), to)
	}
	ops.syncParent = func(dir string) error {
		if runtime.GOOS == "windows" {
			return nil
		}
		parent, err := root.Open(dir)
		if err != nil {
			return err
		}
		defer parent.Close()
		return parent.Sync()
	}
	return atomicWrite(name, data, perm, ops)
}

func atomicWrite(path string, data []byte, perm os.FileMode, ops atomicWriteOps) error {
	return writeAtomicFile(path, perm, ops, func(target io.Writer) error {
		_, err := target.Write(data)
		return err
	})
}

func writeAtomicFile(path string, perm os.FileMode, ops atomicWriteOps, write func(io.Writer) error) error {
	dir := filepath.Dir(path)

	// Create temporary file in the same directory (required for atomic rename)
	tmp, err := ops.createTemp(dir)
	if err != nil {
		return fmt.Errorf("create atomic-write temp file: %w", err)
	}
	tmpPath := tmp.Name()

	// Until the replace succeeds, every failure must remove the private temp
	// file. Close is intentionally also attempted on write/sync failures.
	closed := false
	replaced := false
	defer func() {
		if !closed {
			_ = tmp.Close()
		}
		if !replaced {
			_ = ops.removeTemp(tmpPath)
		}
	}()

	// Write data to temporary file
	if err := write(tmp); err != nil {
		return fmt.Errorf("write atomic-write temp file: %w", err)
	}

	// Apply permissions before Sync so both the contents and mode have reached
	// stable storage before the file becomes visible at the target path. A
	// CreateTemp file starts at 0600, so secret callers never expose broader
	// permissions while their data is being written.
	if err := ops.chmod(tmp, perm); err != nil {
		return fmt.Errorf("set atomic-write temp permissions: %w", err)
	}

	// Sync to disk to ensure data is persisted before rename
	if err := ops.syncFile(tmp); err != nil {
		return fmt.Errorf("sync atomic-write temp file: %w", err)
	}

	if err := tmp.Close(); err != nil {
		closed = true
		return fmt.Errorf("close atomic-write temp file: %w", err)
	}
	closed = true

	// Atomic rename - this is the key operation that makes the write atomic
	// (or an atomic replace on Windows). The temp file is in the same directory,
	// so this cannot cross filesystem boundaries.
	if err := ops.replace(tmpPath, path); err != nil {
		return fmt.Errorf("replace atomic-write target: %w", err)
	}
	replaced = true

	// Syncing the file alone does not make the rename durable on POSIX. Once the
	// replace succeeds there is no temp path left to clean up; if directory sync
	// fails, return the error so the caller knows durability is uncertain.
	if err := ops.syncParent(dir); err != nil {
		return &atomicWriteCommitUncertainError{
			err: fmt.Errorf("sync atomic-write parent directory: %w", err),
		}
	}
	return nil
}

// AtomicWriteString is a convenience wrapper for AtomicWrite that accepts a string.
func AtomicWriteString(path string, content string, perm os.FileMode) error {
	return AtomicWrite(path, []byte(content), perm)
}
