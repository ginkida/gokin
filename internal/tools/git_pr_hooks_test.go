package tools

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestGitPRPushRunsPrePushHook(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell hook")
	}
	repo, remote, marker := setupGitRepo(t), t.TempDir(), filepath.Join(t.TempDir(), "ran")
	runTestGit(t, remote, "init", "--bare", "-q")
	writeTestFiles(t, repo, map[string]string{"a.txt": "one\n"})
	runTestGit(t, repo, "add", ".")
	runTestGit(t, repo, "commit", "-m", "one")
	runTestGit(t, repo, "remote", "add", "origin", remote)
	hook := filepath.Join(repo, ".git", "hooks", "pre-push")
	if err := os.MkdirAll(filepath.Dir(hook), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hook, []byte("#!/bin/sh\ntouch '"+marker+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte("#!/bin/sh\necho https://example.invalid/pr/1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	result := executeTool(t, NewGitPRTool(repo), map[string]any{"action": "create", "title": "x", "body": "y"})
	if !result.Success {
		t.Fatal(resultText(result))
	}
	if _, err := os.Stat(marker); err != nil {
		t.Error("the push skipped the pre-push hook")
	}
}
