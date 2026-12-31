package security

import (
	"os"
	"path/filepath"
	"runtime"
	"sync"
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
// Linux cannot bind a path that does not exist; holdConfigDirectories covers the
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
	// A grant inside .claude has its own protected entries: apply those last.
	result := append(protected, writable...)
	for _, mount := range protected {
		for _, grant := range writable {
			if mount.path != grant.path && pathWithin(mount.path, grant.path) {
				result = append(result, mount)
				break
			}
		}
	}
	return result, nil
}

// heldConfigDirectories counts the running commands that rely on a directory
// created by holdConfigDirectories.
var heldConfigDirectories = struct {
	sync.Mutex
	users map[string]int
}{users: make(map[string]int)}

// holdConfigDirectories creates the missing configuration directories of each
// grant on Linux, so that they can be mounted read-only while a command runs.
// release removes those that are still empty; Git does not see empty
// directories, and anything the user put there meanwhile stays.
func holdConfigDirectories(grants []string) (release func()) {
	if runtime.GOOS != "linux" {
		return func() {}
	}
	held := &heldConfigDirectories
	held.Lock()
	defer held.Unlock()
	var mine []string
	for _, grant := range grants {
		root, err := canonicalSandboxPath(grant)
		if err != nil {
			continue // reported by sandboxConfigMounts
		}
		for _, name := range []string{".gokin", ".claude", filepath.Join(".claude", "worktrees")} {
			path := filepath.Join(root, name)
			if held.users[path] == 0 && os.Mkdir(path, 0o755) != nil {
				continue // it exists already, or nobody can create it
			}
			held.users[path]++
			mine = append(mine, path)
		}
	}
	return sync.OnceFunc(func() {
		held.Lock()
		defer held.Unlock()
		for i := len(mine) - 1; i >= 0; i-- { // children first
			path := mine[i]
			if held.users[path]--; held.users[path] == 0 {
				delete(held.users, path)
				_ = os.Remove(path)
			}
		}
	})
}
