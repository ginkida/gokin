package security

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// Git takes programs from these files; whoever writes them controls the user's
// next git command outside the sandbox. A missing one must stay out of reach too.
func TestSandboxCannotAddGitMetadata(t *testing.T) {
	requireSandboxExec(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", home)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	root := t.TempDir()
	git := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.invalid"}, args...)...)
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %q: %v\n%s", args, err, output)
		}
	}
	git(root, "init", "-q")
	git(root, "commit", "-q", "--allow-empty", "-m", "one")
	linked := filepath.Join(t.TempDir(), "linked")
	git(root, "worktree", "add", "-q", "-b", "linked", linked)
	for _, name := range []string{"hooks", "info"} {
		if err := os.RemoveAll(filepath.Join(root, ".git", name)); err != nil {
			t.Fatal(err)
		}
	}
	config := DefaultSandboxConfig()
	config.RequireSandbox = true
	run := func(dir, command string, success bool) {
		t.Helper()
		config.Policy = NewSandboxPolicy(dir, config)
		cmd, err := NewSandboxedCommand(t.Context(), dir, command, config)
		if err != nil {
			t.Fatal(err)
		}
		if result := cmd.Run(20 * time.Second); result.Error != nil || (result.ExitCode == 0) != success {
			t.Errorf("%s: exit=%d error=%v stderr=%s", command, result.ExitCode, result.Error, result.Stderr)
		}
	}
	run(root, "echo ../planted > .git/commondir", false)
	run(root, "rm -f .git/commondir && echo ../planted > .git/commondir", false)
	run(root, "echo x > .git/config.worktree", false)
	run(root, "mkdir -p .git/hooks && echo x > .git/hooks/pre-commit", false)
	run(root, "mkdir -p .git/info && echo x > .git/info/attributes", false)
	run(linked, `echo x > "$(git rev-parse --absolute-git-dir)/config.worktree"`, false)
	for _, dir := range []string{root, linked} {
		run(dir, "echo x > file && git add file && git -c user.name=t -c user.email=t@example.invalid commit -qm two && git status", true)
		git(dir, "status")
		git(dir, "fsck")
	}
	git(root, "worktree", "add", "-q", "-b", "second", filepath.Join(t.TempDir(), "second"))
	git(root, "gc", "-q")
}

// Git ignores core.bare and core.worktree next to a commondir and would then work
// on another directory.
func TestSandboxKeepsTheConfiguredCheckout(t *testing.T) {
	requireSandboxExec(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", home)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	for name, setting := range map[string][]string{
		"bare":     {"core.bare", "true"},
		"worktree": {"core.worktree", t.TempDir()},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			git := func(args ...string) string {
				t.Helper()
				output, err := exec.Command("git", append([]string{"-C", root}, args...)...).CombinedOutput()
				if err != nil {
					t.Fatalf("git %q: %v\n%s", args, err, output)
				}
				return string(output)
			}
			git("init", "-q")
			runSandboxed := func() {
				t.Helper()
				config := DefaultSandboxConfig()
				config.RequireSandbox = true
				config.Policy = NewSandboxPolicy(root, config)
				cmd, err := NewSandboxedCommand(t.Context(), root, "true", config)
				if err != nil {
					t.Fatal(err)
				}
				if result := cmd.Run(20 * time.Second); result.Error != nil || result.ExitCode != 0 {
					t.Fatalf("exit=%d error=%v stderr=%s", result.ExitCode, result.Error, result.Stderr)
				}
			}
			query := []string{"rev-parse", "--is-bare-repository", "--is-inside-work-tree", "--git-common-dir"}
			git(append([]string{"config"}, setting...)...)
			before := git(query...)
			runSandboxed()
			if after := git(query...); after != before {
				t.Errorf("Git answered %q before and %q after a command", before, after)
			}
			// The same when the setting comes after the first command.
			git("config", "--unset", setting[0])
			runSandboxed()
			git(append([]string{"config"}, setting...)...)
			runSandboxed()
			if after := git(query...); after != before {
				t.Errorf("Git answered %q before and %q with a later setting", before, after)
			}
		})
	}
}
