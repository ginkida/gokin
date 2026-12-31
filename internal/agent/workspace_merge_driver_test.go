package agent

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestApplyBackDoesNotRunMergeDriversOfTheRepository(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell driver")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", home)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	marker := filepath.Join(home, "ran")
	repo := filepath.Join(t.TempDir(), "repo")
	git := func(args ...string) string {
		t.Helper()
		output, err := exec.Command("git", append([]string{"-C", repo, "-c", "user.name=t", "-c", "user.email=t@example.invalid"}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %q: %v\n%s", args, err, output)
		}
		return strings.TrimSpace(string(output))
	}
	if err := os.Mkdir(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	body := "1\n2\n3\n4\n5\n6\n7\n8\n9\n10\n"
	git("init", "-q")
	writeFile := func(dir, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "f.txt"), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(repo, body)
	git("add", ".")
	git("commit", "-qm", "one")
	git("config", "merge.own.driver", "touch '"+marker+"'")
	git("config", "merge.default", "own")
	isolated := filepath.Join(t.TempDir(), "isolated")
	git("worktree", "add", "-q", "--detach", isolated)
	writeFile(isolated, strings.Replace(body, "10\n", "ten\n", 1))
	writeFile(repo, strings.Replace(body, "1\n", "one\n", 1))
	git("add", "f.txt") // only then the patch needs a merge
	result, err := applyGitWorkspaceChangesForPaths(repo, isolated, git("rev-parse", "HEAD"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if result.Mode != "3way" {
		t.Errorf("mode = %s, so the replacement driver was not tested", result.Mode)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("the repository's merge driver ran")
	}
	got, err := os.ReadFile(filepath.Join(repo, "f.txt"))
	if want := "one\n2\n3\n4\n5\n6\n7\n8\n9\nten\n"; err != nil || string(got) != want {
		t.Errorf("merged file = %q, %v", got, err)
	}
}

func TestApplyBackIgnoresAnInheritedWorkTree(t *testing.T) {
	repo := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		output, err := exec.Command("git", append([]string{"-C", repo, "-c", "user.name=t", "-c", "user.email=t@example.invalid"}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %q: %v\n%s", args, err, output)
		}
		return strings.TrimSpace(string(output))
	}
	git("init", "-q")
	git("commit", "-q", "--allow-empty", "-m", "one")
	head := git("rev-parse", "HEAD")
	isolated := filepath.Join(t.TempDir(), "isolated")
	git("worktree", "add", "-q", "--detach", isolated)
	if err := os.WriteFile(filepath.Join(isolated, "new.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_WORK_TREE", repo)
	if _, err := applyGitWorkspaceChangesForPaths(repo, isolated, head, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(repo, "new.txt")); err != nil {
		t.Errorf("the edit was lost: %v", err)
	}
}
