package security

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestSandboxCannotWriteProjectConfig(t *testing.T) {
	requireSandboxExec(t)
	t.Setenv("HOME", t.TempDir())
	work := t.TempDir()
	for _, dir := range []string{".claude/worktrees/one", ".gokin"} {
		if err := os.MkdirAll(filepath.Join(work, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(work, ".mcp.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	config := DefaultSandboxConfig()
	config.RequireSandbox = true
	run := func(root, command string, success bool) {
		t.Helper()
		config.Policy = NewSandboxPolicy(root, config)
		cmd, err := NewSandboxedCommand(t.Context(), root, command, config)
		if err != nil {
			t.Fatal(err)
		}
		result := cmd.Run(20 * time.Second)
		if result.Error != nil || (result.ExitCode == 0) != success {
			t.Errorf("%s: exit=%d error=%v stderr=%s", command, result.ExitCode, result.Error, result.Stderr)
		}
	}
	run(work, "echo x > .claude/settings.json", false)
	run(work, "echo x > .gokin/hooks.yaml", false)
	run(work, "echo x > .mcp.json", false)
	run(work, "mv .gokin moved", false)
	run(work, "cat .mcp.json", true)
	run(work, "echo x > ordinary", true)
	run(work, "echo x > .claude/worktrees/one/file", true)
	// A session whose own root is a worktree below .claude can work there.
	run(filepath.Join(work, ".claude", "worktrees", "one"), "echo x > inside", true)

	empty := t.TempDir()
	run(empty, "echo x > .claude/settings.json || mkdir .claude && echo x > .claude/settings.json", false)
	run(empty, "mkdir ready && echo x > ready/hooks.yaml && mv -T ready .gokin 2>/dev/null || mkdir .gokin && echo x > .gokin/hooks.yaml", false)
	run(empty, "mkdir -p .claude/worktrees/new && echo x > .claude/worktrees/new/file && rm -r .claude/worktrees/new", runtime.GOOS == "linux")
	if runtime.GOOS == "darwin" {
		run(empty, "echo x > .mcp.json", false)
	}
	for _, name := range []string{".claude/settings.json", ".gokin/hooks.yaml"} {
		if _, err := os.Lstat(filepath.Join(empty, name)); !os.IsNotExist(err) {
			t.Errorf("%s was written: %v", name, err)
		}
	}
}

// Another process may rely on the directories as mount points.
func TestConfigDirectoriesStayAfterACommand(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("placeholders are needed on Linux only")
	}
	root := t.TempDir()
	createConfigDirectories([]string{root})
	createConfigDirectories([]string{root})
	for _, name := range []string{".gokin", ".claude", ".claude/worktrees"} {
		if info, err := os.Stat(filepath.Join(root, name)); err != nil || !info.IsDir() {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// Later mounts win, so the last one that covers a path decides.
func TestNestedGrantsKeepWorktreesWritable(t *testing.T) {
	root, err := canonicalSandboxPath(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	inner := filepath.Join(root, ".claude", "worktrees", "one")
	if err := os.MkdirAll(filepath.Join(inner, ".claude", "worktrees", "two"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, grants := range [][]string{{root, inner}, {inner, root}} {
		mounts, err := sandboxConfigMounts(grants)
		if err != nil {
			t.Fatal(err)
		}
		for path, want := range map[string]bool{
			filepath.Join(root, ".claude", "settings.json"):                false,
			filepath.Join(inner, "main.go"):                                true,
			filepath.Join(inner, ".claude", "settings.json"):               false,
			filepath.Join(inner, ".claude", "worktrees", "two", "main.go"): true,
		} {
			writable := true
			for _, mount := range mounts {
				if pathWithin(path, mount.path) {
					writable = mount.writable
				}
			}
			if writable != want {
				t.Errorf("grants %v: %s writable = %v", grants, path, writable)
			}
		}
	}
}
