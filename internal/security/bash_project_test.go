package security

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func projectSandbox(t *testing.T) (string, func(string, ...string) *SandboxResult) {
	t.Helper()
	requireSandboxExec(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, "cache"))
	work, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return work, func(command string, dirs ...string) *SandboxResult {
		t.Helper()
		config := DefaultSandboxConfig()
		config.RequireSandbox = true
		config.Scope = CommandScope{WorkDir: work, AllowedDirs: dirs}
		cmd, err := NewSandboxedCommand(t.Context(), work, command, config)
		if err != nil {
			t.Fatal(err)
		}
		result := cmd.Run(20 * time.Second)
		if result.Error != nil {
			t.Fatalf("%s: %v", command, result.Error)
		}
		return result
	}
}

func writeProjectFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestBashSandboxProtectsExistingProjectExecutionFiles(t *testing.T) {
	work, run := projectSandbox(t)
	extra, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	files := []string{
		".mcp.json", ".claude/settings.json", ".claude/settings.local.json", ".claude/skills/one/SKILL.md",
		".claude/skills/one/.claude-plugin/plugin.json", ".gokin/hooks.yaml", ".gokin/config.yaml", ".gokin/skills/two/SKILL.md",
	}
	for _, root := range []string{work, extra} {
		for _, name := range files {
			writeProjectFile(t, filepath.Join(root, name), "original")
		}
	}
	for _, root := range []string{work, extra} {
		for _, name := range files {
			path := filepath.Join(root, name)
			for _, command := range []string{
				"printf planted > '" + path + "'",
				"printf planted > planted && mv -f planted '" + path + "'",
				"rm -f '" + path + "'",
			} {
				if run(command, extra).ExitCode == 0 {
					t.Errorf("%s succeeded", command)
				}
			}
			if data, err := os.ReadFile(path); err != nil || string(data) != "original" {
				t.Errorf("%s changed: %q %v", path, data, err)
			}
			if result := run("cat '"+path+"'", extra); result.ExitCode != 0 || string(result.Stdout) != "original" {
				t.Errorf("%s is not readable: %+v", path, result)
			}
		}
		for _, dir := range []string{".claude", ".gokin"} {
			if run("mv '"+filepath.Join(root, dir)+"' '"+filepath.Join(root, "moved")+"'", extra).ExitCode == 0 {
				t.Errorf("%s was renamed away", dir)
			}
		}
	}
}

func TestBashSandboxKeepsOrdinaryFilesWritable(t *testing.T) {
	work, run := projectSandbox(t)
	writeProjectFile(t, filepath.Join(work, ".claude/worktrees/wt/.claude/settings.json"), "original")
	for _, command := range []string{
		// A managed worktree is another checkout: git must be able to fill it.
		"printf new > .claude/worktrees/wt/.claude/settings.json",
		"printf new > settings.json && mkdir -p docs && printf new > docs/config.yaml",
	} {
		if result := run(command); result.ExitCode != 0 {
			t.Errorf("%s: %s", command, result.Stderr)
		}
	}
}

// Linux cannot hide an absent path without creating it on the host.
func TestBashSandboxProtectsAbsentProjectExecutionFiles(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("absent paths are covered on macOS only")
	}
	work, run := projectSandbox(t)
	for _, command := range []string{
		"printf planted > .mcp.json",
		"printf planted > .MCP.json",
		"mkdir -p .claude",
		"mkdir staged && printf planted > staged/hooks.yaml && mv staged .gokin",
		"ln -s staged .claude",
	} {
		if run(command).ExitCode == 0 {
			t.Errorf("%s succeeded", command)
		}
	}
	for _, dir := range []string{".claude", ".gokin"} {
		if err := os.Mkdir(filepath.Join(work, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{
		".claude/settings.json", ".claude/\u017fettings.json", ".claude/settings.local.json", ".claude/skills/x",
		".gokin/hooks.yaml", ".gokin/HOOKS.yaml", ".gokin/hoo\u212as.yaml", ".gokin/con\ufb01g.yaml", ".gokin/skills/x",
	} {
		if run("mkdir -p '"+path+"'").ExitCode == 0 {
			t.Errorf("%s was created", path)
		}
	}
}

func TestBashSandboxProtectsLinkedProjectConfig(t *testing.T) {
	work, run := projectSandbox(t)
	writeProjectFile(t, filepath.Join(work, "shared", "settings.json"), "original")
	if err := os.Symlink("shared", filepath.Join(work, ".claude")); err != nil {
		t.Fatal(err)
	}
	if run("printf planted > shared/settings.json").ExitCode == 0 {
		t.Error("the link target was changed")
	}
	if result := run("printf ok > other && ls shared"); result.ExitCode != 0 {
		t.Errorf("an ordinary file: %s", result.Stderr)
	}
	if runtime.GOOS == "darwin" && run("rm .claude").ExitCode == 0 {
		t.Error("the link was replaced")
	}
}
