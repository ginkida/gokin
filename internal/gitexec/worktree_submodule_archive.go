package gitexec

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"

	"github.com/google/uuid"

	"gokin/internal/fileutil"
	"gokin/internal/securefs"
)

const submoduleRecoveryDir = "gokin-submodule-recovery"

// removeInspectedCheckout preserves the checkout's submodule object stores
// before asking Git to remove the checkout and its administrative directory.
func removeInspectedCheckout(ctx context.Context, run func(...string) (string, error), checkout RegisteredWorktree, force, archive bool) (string, error) {
	args := []string{"worktree", "remove"}
	if force || archive {
		args = append(args, "--force")
	}
	args = append(args, "--", checkout.Path)
	modules := filepath.Join(checkout.AdminDir, "modules")
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if !archive {
		if _, err := os.Lstat(modules); !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("submodule Git data appeared after worktree inspection")
		}
		_, err := run(args...)
		return "", err
	}
	root, err := securefs.OpenCanonicalRoot(checkout.CommonDir)
	if err != nil {
		return "", err
	}
	defer root.Close()
	source, err := filepath.Rel(checkout.CommonDir, modules)
	if err != nil || !filepath.IsLocal(source) || filepath.Dir(checkout.AdminDir) != filepath.Join(checkout.CommonDir, "worktrees") {
		return "", fmt.Errorf("could not locate the worktree's submodule Git data")
	}
	info, err := root.Lstat(source)
	if err != nil || !info.IsDir() {
		return "", fmt.Errorf("the worktree's submodule Git data changed after inspection")
	}
	if err := root.Mkdir(submoduleRecoveryDir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return "", err
	}
	if info, err := root.Lstat(submoduleRecoveryDir); err != nil || !info.IsDir() {
		return "", fmt.Errorf("submodule recovery path is not a directory")
	}
	recovery := filepath.Join(submoduleRecoveryDir, uuid.NewString())
	if err := root.Mkdir(recovery, 0700); err != nil {
		return "", err
	}
	const recordName = "worktree.txt"
	record := filepath.Join(recovery, recordName)
	absolute := filepath.Join(checkout.CommonDir, recovery)
	archiveRoot, err := root.OpenRoot(recovery)
	if err != nil {
		_ = root.Remove(recovery)
		return "", err
	}
	err = fileutil.AtomicWriteInRoot(archiveRoot, recordName, []byte(checkout.Path+"\n"+modules+"\n"), 0600, ctx.Err)
	_ = archiveRoot.Close()
	if err != nil {
		_ = root.Remove(record)
		_ = root.Remove(recovery)
		return "", err
	}
	destination := filepath.Join(recovery, "modules")
	if err := root.Rename(source, destination); err != nil {
		_ = root.Remove(record)
		_ = root.Remove(recovery)
		return "", fmt.Errorf("preserve submodule Git data: %w", err)
	}
	removeErr := ctx.Err()
	if removeErr == nil && runtime.GOOS != "windows" {
		for _, directory := range []string{recovery, submoduleRecoveryDir, ".", filepath.Dir(source)} {
			if err := syncWorktreeDirectory(root, directory); err != nil {
				removeErr = fmt.Errorf("sync preserved submodule Git data: %w", err)
				break
			}
		}
	}
	if removeErr == nil && !force {
		status, err := run("status", "--porcelain=v1", "-z", "--ignored", "--untracked-files=all", "--ignore-submodules=all")
		if err != nil || status != "" {
			removeErr = fmt.Errorf("the checkout changed while preserving submodule Git data")
		}
	}
	if removeErr == nil {
		_, removeErr = run(args...)
	}
	if removeErr == nil {
		return absolute, nil
	}
	if _, err := os.Lstat(checkout.Path); err == nil {
		if _, err := root.Lstat(source); errors.Is(err, os.ErrNotExist) {
			if err := root.Rename(destination, source); err == nil {
				_ = root.Remove(record)
				_ = root.Remove(recovery)
				return "", removeErr
			}
		}
	}
	return absolute, removeErr
}

func syncWorktreeDirectory(root *os.Root, path string) error {
	dir, err := root.Open(path)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}
