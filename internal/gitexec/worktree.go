package gitexec

import (
	"fmt"
	"io"
	"path/filepath"
	"runtime"
	"strings"

	"gokin/internal/securefs"
)

// LinkedWorktreeDirectories resolves a registered linked checkout. Git's
// reciprocal pointers and standard layout must agree before trusting metadata
// outside the checkout.
func LinkedWorktreeDirectories(checkout string) (admin, common string, err error) {
	target, err := readWorktreePointer(checkout, ".git")
	if err != nil {
		return "", "", err
	}
	target, ok := strings.CutPrefix(target, "gitdir: ")
	if !ok || target == "" {
		return "", "", fmt.Errorf("invalid linked worktree marker")
	}
	admin = worktreePointerPath(checkout, target)
	commonPointer, err := readWorktreePointer(admin, "commondir")
	if err != nil {
		return "", "", err
	}
	common = worktreePointerPath(admin, commonPointer)
	if filepath.Base(common) != ".git" || !sameWorktreePath(filepath.Dir(admin), filepath.Join(common, "worktrees")) {
		return "", "", fmt.Errorf("invalid linked worktree directory layout")
	}
	backlink, err := readWorktreePointer(admin, "gitdir")
	if err != nil || !sameWorktreePath(worktreePointerPath(admin, backlink), filepath.Join(checkout, ".git")) {
		return "", "", fmt.Errorf("linked worktree backlink does not match the checkout")
	}
	if runtime.GOOS == "windows" {
		// Match the spelling returned by WorktreeRepository and startup path
		// resolution even when Git's recorded drive or directory case differs.
		admin, err = filepath.EvalSymlinks(admin)
		if err == nil {
			common, err = filepath.EvalSymlinks(common)
		}
		if err != nil {
			return "", "", err
		}
	}
	return admin, common, nil
}

func worktreePointerPath(base, pointer string) string {
	if !filepath.IsAbs(pointer) {
		pointer = filepath.Join(base, pointer)
	}
	return filepath.Clean(pointer)
}

func readWorktreePointer(directory, name string) (string, error) {
	file, err := securefs.OpenRootRegularRead(directory, name)
	if err != nil {
		return "", err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, 4097))
	if err != nil {
		return "", err
	}
	line := strings.TrimSuffix(strings.TrimSuffix(string(data), "\n"), "\r")
	if len(data) > 4096 || line == "" || strings.ContainsAny(line, "\r\n\x00") {
		return "", fmt.Errorf("invalid linked worktree pointer %s", name)
	}
	return line, nil
}
