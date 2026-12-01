package securefs

import (
	"os"
	"path/filepath"
)

func SessionStorageDir() (string, error) {
	if data := os.Getenv("XDG_DATA_HOME"); data != "" {
		return filepath.Join(data, "gokin", "sessions"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".local", "share", "gokin", "sessions"), nil
}

// WorktreeOwnerStorageDir resolves the private path without creating files.
func WorktreeOwnerStorageDir() (string, error) {
	dir, err := SessionStorageDir()
	if err != nil {
		return "", err
	}
	dir, err = filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	// The data path may use a platform alias such as /var on macOS.
	if canonical, err := filepath.EvalSymlinks(filepath.Dir(dir)); err == nil {
		dir = filepath.Join(canonical, filepath.Base(dir))
	}
	return filepath.Join(dir, "worktree-owners"), nil
}
