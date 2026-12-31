package tools

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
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

func TestGitStatusDecodesPathsAndKeepsRawPorcelain(t *testing.T) {
	dir := newGitCommitTestRepo(t)
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = dir
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, output)
		}
		return string(output)
	}
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	source := "old -> draft.txt"
	target := " отчёт -> готовый файл.txt "
	untracked := "line\nbreak.txt"
	wantSource := `"old -> draft.txt"`
	wantTarget := `" отчёт -> готовый файл.txt "`
	wantUntracked := `"line\nbreak.txt"`
	if runtime.GOOS == "windows" {
		source, target, untracked = "old draft.txt", "отчёт готовый файл.txt", "new file.txt"
		wantSource, wantTarget, wantUntracked = `"old draft.txt"`, `"отчёт готовый файл.txt"`, `"new file.txt"`
	}
	write(source, "original contents\n")
	run("add", "--", source)
	run("commit", "-m", "base")
	run("config", "core.quotePath", "true")
	run("config", "status.renames", "true")
	run("mv", "--", source, target)
	write(target, "edited after rename\n")
	write(untracked, "untracked\n")

	result, err := NewGitStatusTool(dir).Execute(t.Context(), map[string]any{"short": true})
	if err != nil || !result.Success {
		t.Fatalf("git status: %+v %v", result, err)
	}
	summary, raw, ok := strings.Cut(result.Content, "\nRaw:\n")
	for _, want := range []string{
		"1 staged, 1 unstaged, 1 untracked",
		"renamed " + wantSource + " -> " + wantTarget,
		"modified " + wantTarget + " (+ unstaged)",
		"Untracked (1): " + wantUntracked,
	} {
		if !strings.Contains(summary, want) {
			t.Errorf("summary omitted %q:\n%s", want, summary)
		}
	}
	if want := run("status", "--porcelain=v1"); !ok || raw != want {
		t.Fatalf("raw output = %q, want %q", raw, want)
	}
}
