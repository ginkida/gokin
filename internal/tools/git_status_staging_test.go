package tools

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestGitStatusReportsStagedAndUnstagedSameFile(t *testing.T) {
	dir := resolvedTempDir(t)
	initGitRepo(t, dir)
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, output)
		}
	}
	file := filepath.Join(dir, "file.txt")
	write := func(content string) {
		t.Helper()
		if err := os.WriteFile(file, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("base\n")
	run("add", "file.txt")
	run("-c", "core.hooksPath=/dev/null", "-c", "commit.gpgsign=false", "commit", "-m", "base")
	write("staged\n")
	run("add", "file.txt")
	write("unstaged\n")
	result, err := NewGitStatusTool(dir).Execute(t.Context(), map[string]any{"short": true})
	if err != nil || !result.Success {
		t.Fatalf("git status: %+v %v", result, err)
	}
	for _, want := range []string{"1 staged", "1 unstaged", "Staged (ready to commit)", "Unstaged (modified but not staged)", "modified file.txt (+ unstaged)", "MM file.txt"} {
		if !strings.Contains(result.Content, want) {
			t.Errorf("git status omitted %q:\n%s", want, result.Content)
		}
	}
}
