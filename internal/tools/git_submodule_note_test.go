package tools

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestDiffToolsMentionEditsInsideSubmodules(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	lib := filepath.Join(root, "lib")
	git := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "commit.gpgsign=false"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %q: %v\n%s", args, err, out)
		}
	}
	write := func(path, body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	git(root, "init", "-q")
	git(root, "init", "-q", lib)
	write(filepath.Join(lib, "file"), "one\n")
	git(lib, "add", ".")
	git(lib, "commit", "-qm", "one")
	write(filepath.Join(root, "main.go"), "package main\n")
	git(root, "add", ".")
	git(root, "commit", "-qm", "one")
	write(filepath.Join(lib, "file"), "two\n")

	for _, edited := range []bool{false, true} { // of the outer repository
		if edited {
			write(filepath.Join(root, "main.go"), "package other\n")
		}
		for file, want := range map[string]bool{"": true, "lib": true, "main.go": false} {
			args := map[string]any{}
			if file != "" {
				args["file"] = file
			}
			for _, tool := range []Tool{NewGitDiffTool(root), NewReviewChangesTool(root)} {
				result, err := tool.Execute(t.Context(), args)
				if err != nil || !result.Success {
					t.Fatalf("%s(%q): %v %s", tool.Name(), file, err, result.Error)
				}
				if got := strings.Contains(result.Content, "submodule"); got != want {
					t.Errorf("%s(%q), outer edit %v: mentions the submodule = %v\n%s", tool.Name(), file, edited, got, result.Content)
				}
			}
		}
	}
}
