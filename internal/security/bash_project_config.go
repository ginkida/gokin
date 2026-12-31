package security

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

// sandboxConfigMounts keeps sandboxed commands from writing files that gokin
// itself later acts on outside the sandbox: hooks and permissions in .claude and
// .gokin, server commands in .mcp.json. Without it, code confined to the
// workspace could leave a hook there and have the host run it.
//
// The directories are protected whole, because a prepared directory could
// otherwise be renamed into place. Linked worktrees below .claude/worktrees stay
// writable, as does any grant that lies inside a protected directory.
//
// Linux cannot bind a path that does not exist; createConfigDirectories covers the
// directories there. A missing .mcp.json is protected once it exists: a
// placeholder file would end up in commits, and gokin does not load that file
// from a project.
func sandboxConfigMounts(grants []string) ([]sandboxMount, error) {
	var protected, writable []sandboxMount
	var roots []string
	for _, grant := range grants {
		root, err := canonicalSandboxPath(grant)
		if err != nil {
			return nil, err
		}
		roots = append(roots, root)
		for _, name := range []string{".claude", ".gokin", ".mcp.json"} {
			entry := filepath.Join(root, name)
			info, err := os.Lstat(entry)
			linked := err == nil && info.Mode()&os.ModeSymlink != 0
			if !linked || runtime.GOOS != "linux" {
				protected = append(protected, sandboxMount{entry, false})
			}
			if linked {
				if target, err := canonicalSandboxPath(entry); err == nil {
					protected = append(protected, sandboxMount{target, false})
				}
			}
		}
		worktrees := filepath.Join(root, ".claude", "worktrees")
		info, err := os.Lstat(worktrees)
		if err == nil && info.IsDir() || os.IsNotExist(err) && runtime.GOOS == "darwin" {
			writable = append(writable, sandboxMount{worktrees, true})
		}
	}
	for _, root := range roots {
		for _, mount := range protected {
			if pathWithin(root, mount.path) {
				writable = append(writable, sandboxMount{root, true})
				break
			}
		}
	}
	// Later mounts win. A grant inside .claude has its own protected entries and
	// worktrees, so parents go first; on one path the grant wins.
	result := append(protected, writable...)
	depth := func(mount sandboxMount) int { return strings.Count(mount.path, string(filepath.Separator)) }
	slices.SortStableFunc(result, func(a, b sandboxMount) int { return depth(a) - depth(b) })
	return result, nil
}

// createConfigDirectories creates the missing configuration directories of each
// grant on Linux, so that they can be mounted read-only while a command runs.
// They are never removed: removing one that is a mount point in the sandbox of
// another gokin process would drop that mount, and with it the protection. Git
// does not see empty directories.
func createConfigDirectories(grants []string) {
	if runtime.GOOS != "linux" {
		return
	}
	for _, grant := range grants {
		root, err := canonicalSandboxPath(grant)
		if err != nil {
			continue // reported by sandboxConfigMounts
		}
		for _, name := range []string{".gokin", ".claude", filepath.Join(".claude", "worktrees")} {
			_ = os.Mkdir(filepath.Join(root, name), 0o755) // it may exist, or the grant may be read-only
		}
	}
}
