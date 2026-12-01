package permission

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

func TestSDKPlanGitChecksDeletedPathsAndRejectsOtherGitOperations(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses Unix Git in plan mode")
	}
	work, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("/usr/bin/git", args...)
		cmd.Dir = work
		cmd.Env = []string{"PATH=/usr/bin:/bin", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull}
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, output)
		}
	}
	git("init", "-q")
	path := filepath.Join(work, "removed.txt")
	if err := os.WriteFile(path, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	git("add", "removed.txt")
	git("-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "-qm", "fixture")
	git("rm", "-q", "removed.txt")
	manager := NewManager(DefaultRules(), true)
	manager.SetSDKMode("plan")
	ctx := ContextWithLocalSDKPlanMode(ContextWithWorkDir(t.Context(), work))
	ctx = WithScopedBashBoundary(ctx, func(path string) bool {
		rel, err := filepath.Rel(work, path)
		return err == nil && filepath.IsLocal(rel)
	})
	allowed := func(command string) bool {
		t.Helper()
		args := map[string]any{"command": command, ExecutionScopeArg: map[string]any{"cwd": work}}
		response, err := manager.Check(ctx, "bash", args)
		if err != nil {
			t.Fatal(err)
		}
		return response.Allowed
	}
	if !allowed("git status --short") || !allowed("git diff --cached") {
		t.Fatal("expected inspection commands to be allowed")
	}
	if !allowed("git status --short && pwd") || !allowed("git diff --cached | grep -F removed.txt") {
		t.Fatal("expected compound Git inspection commands to be allowed")
	}
	manager.SetLaunchToolRules(RunToolRules{Deny: []string{"read(./removed.txt)"}})
	if allowed("git diff --cached") || allowed("git status --short") {
		t.Fatal("a HEAD path removed from disk and the index bypassed Read policy")
	}
	if allowed("git diff --cached -- removed.txt") || !allowed("git diff --cached -- other.txt") {
		t.Fatal("literal filtering did not preserve Read policy for selected paths")
	}
	if allowed("git diff --cached -- ':(glob)rem*.txt'") || allowed("git diff --cached -- ':(glob)removed.txt'") ||
		!allowed("git diff --cached -- ':(glob)other*.txt'") {
		t.Fatal("pattern filtering did not check deleted HEAD paths")
	}
	if err := os.WriteFile(filepath.Join(work, "ignored-match.txt"), []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	manager.SetLaunchToolRules(RunToolRules{Deny: []string{"read(./removed.txt)", "read(./ignored-match.txt)"}})
	if allowed("git status --short -- ':(glob)**/ignored-*.txt'") || !allowed("git status --short -- ':(glob)visible-*.txt'") {
		t.Fatal("pattern filtering did not check untracked worktree paths")
	}
	for _, command := range []string{
		"git status --short -- ':(exclude)ignored-*' ':(exclude)removed.txt'",
		"git diff --cached -- . ':!removed.txt' ':^ignored-match.txt'",
		"git diff --cached -- ':(glob)**/*.txt' ':(glob,exclude)rem*.txt' ':(literal,exclude)ignored-match.txt'",
	} {
		if !allowed(command) {
			t.Errorf("excluded restricted paths still blocked %q", command)
		}
	}
	if allowed("git diff --cached -- . ':(exclude)removed.txt'") || allowed("git status --short -- ':(exclude)ignored-match.txt'") {
		t.Fatal("a non-excluded denied path stayed in the Git selection")
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(work, "linked")); err != nil {
		t.Fatal(err)
	}
	if allowed("git status --short -- linked/missing.txt") || allowed("git status --short -- linked") {
		t.Fatal("selected paths through symlinks must stay blocked")
	}
	for _, command := range []string{"git diff --output=out.txt", "git add removed.txt", "git status && touch new.txt", "git diff --ext-diff", "git status --short -- other.txt && git diff --cached -- removed.txt | grep -F impossible"} {
		if allowed(command) {
			t.Errorf("accepted unsupported Git operation %q", command)
		}
	}
	for _, command := range []string{"git diff -- ../outside", "git diff -- .git/config", "git diff -- ':(glob)../*'", "git diff -- ':(exclude)../*'", "git diff -- ':(exclude,attr:test)*'", "git diff -- /tmp/x"} {
		if allowed(command) {
			t.Errorf("accepted an invalid Git path in %q", command)
		}
	}
}
