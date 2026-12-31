package agent

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The outer patch cannot carry edits inside a submodule. Reporting success would
// delete the worktree that holds the only copy.
func TestIsolatedWorkspaceRefusesToDropSubmoduleEdits(t *testing.T) {
	root := t.TempDir()
	git := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "protocol.file.allow=always", "-c", "user.name=t", "-c", "user.email=t@example.test"}, args...)...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	library, repo := filepath.Join(root, "library"), filepath.Join(root, "repo")
	for _, dir := range []string{library, repo} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		git(dir, "init", "-q")
		if err := os.WriteFile(filepath.Join(dir, "file"), []byte("one\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		git(dir, "add", ".")
		git(dir, "commit", "-qm", "init")
	}
	git(repo, "submodule", "add", "-q", library, "lib")
	git(repo, "commit", "-qm", "submodule")
	base := git(repo, "rev-parse", "HEAD")
	isolated := filepath.Join(root, "isolated")
	git(repo, "worktree", "add", "-q", "--detach", isolated)
	git(isolated, "submodule", "update", "-q", "--init")

	if result, err := applyGitWorkspaceChangesForPaths(repo, isolated, base, nil); err != nil || len(result.ChangedFiles) != 0 {
		t.Fatalf("clean submodule: %+v, %v", result, err)
	}
	if err := os.WriteFile(filepath.Join(isolated, "lib", "file"), []byte("two\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := applyGitWorkspaceChangesForPaths(repo, isolated, base, nil); err == nil || !strings.Contains(err.Error(), "lib") {
		t.Errorf("apply back: %v", err)
	}
	if _, err := collectGitWorkspaceChangePreviews(isolated, base); err == nil || !strings.Contains(err.Error(), "lib") {
		t.Errorf("previews: %v", err)
	}
}
