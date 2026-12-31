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
	for _, name := range []string{".claude", ".gokin"} {
		if _, err := os.Lstat(filepath.Join(empty, name)); !os.IsNotExist(err) {
			t.Errorf("%s was left behind: %v", name, err)
		}
	}
}

func TestHeldConfigDirectories(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("placeholders are needed on Linux only")
	}
	root := t.TempDir()
	first := holdConfigDirectories([]string{root})
	second := holdConfigDirectories([]string{root})
	first()
	first()
	if _, err := os.Stat(filepath.Join(root, ".claude", "worktrees")); err != nil {
		t.Fatalf("removed while another command relies on it: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, ".gokin", "config.yaml"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	second()
	if _, err := os.Stat(filepath.Join(root, ".claude")); !os.IsNotExist(err) {
		t.Errorf("empty .claude left behind: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, ".gokin", "config.yaml")); err != nil {
		t.Errorf("a file the user created was removed: %v", err)
	}
}
