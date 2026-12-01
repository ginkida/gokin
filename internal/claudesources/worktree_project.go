package claudesources

import (
	"os"
	"path/filepath"
)

// WorktreeProjectRoot selects the main checkout's project definitions only
// when this registered worktree has no directory of that kind.
func WorktreeProjectRoot(checkout, kind string) string {
	switch kind {
	case "agents", "skills", "commands":
	default:
		return checkout
	}
	config := filepath.Join(checkout, ".claude")
	info, err := os.Lstat(config)
	switch {
	case err == nil && info.IsDir():
		if _, err := os.Lstat(filepath.Join(config, kind)); !os.IsNotExist(err) {
			return checkout
		}
	case !os.IsNotExist(err):
		return checkout
	}
	if info, err := os.Lstat(filepath.Join(checkout, ".git")); err != nil || !info.Mode().IsRegular() {
		return checkout
	}
	main := mainLocalCheckout(checkout)
	if main == "" || main == checkout || !ownedDirectory(main) {
		return checkout
	}
	if home, err := os.UserHomeDir(); err == nil && resolveGitPath(main, home) == main {
		return checkout
	}
	config = filepath.Join(main, ".claude")
	if ownedDirectory(config) && ownedDirectory(filepath.Join(config, kind)) {
		return main
	}
	return checkout
}
