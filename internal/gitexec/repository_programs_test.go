//go:build !windows

package gitexec

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestDiffFlagsFollowTheSubcommand(t *testing.T) {
	for _, test := range []struct{ in, want []string }{
		{[]string{"--literal-pathspecs", "diff", "--", "log"}, []string{"--literal-pathspecs", "diff", "--no-ext-diff", "--no-textconv", "--submodule=short", "--", "log"}},
		{[]string{"-C", "diff", "-c", "a=b", "status"}, []string{"-C", "diff", "-c", "a=b", "status"}},
		{[]string{"log", "--oneline"}, []string{"log", "--no-ext-diff", "--no-textconv", "--submodule=short", "--no-show-signature", "--pretty=medium", "--oneline"}},
		{[]string{"blame", "x"}, []string{"blame", "--no-textconv", "x"}},
		{[]string{"rev-parse", "diff"}, []string{"rev-parse", "diff"}},
	} {
		if got := withoutDiffPrograms(test.in); !slices.Equal(got, test.want) {
			t.Errorf("%q: got %q, want %q", test.in, got, test.want)
		}
	}
}

// Each program a repository can name leaves a marker when it runs.
func TestReadOnlyGitRunsNoRepositoryPrograms(t *testing.T) {
	home, repo, marker := t.TempDir(), t.TempDir(), filepath.Join(t.TempDir(), "ran")
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", home)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	setup := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %q: %v\n%s", args, err, out)
		}
	}
	write := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repo, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	setup("init", "-q")
	setup("config", "user.name", "t")
	setup("config", "user.email", "t@example.invalid")
	write("a.txt", "one\n")
	write(".gitattributes", "*.txt filter=evil diff=evil\n")
	setup("add", ".")
	setup("commit", "-qm", "one")
	program := "sh -c 'touch " + marker + "; cat'"
	setup("config", "filter.evil.clean", program)
	setup("config", "filter.evil.required", "true")
	setup("config", "diff.evil.textconv", "touch "+marker+"; cat")
	setup("config", "diff.evil.command", "touch "+marker+"; true")
	setup("config", "diff.external", "touch "+marker+"; true")
	write("a.txt", "two\n")

	run := func(args ...string) {
		t.Helper()
		cmd := CommandContext(t.Context(), args...)
		cmd.Dir = repo
		if err := SecureUnattended(t.Context(), cmd); err != nil {
			t.Fatal(err)
		}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %q: %v\n%s", args, err, out)
		}
		if _, err := os.Stat(marker); err == nil {
			t.Errorf("git %q ran a program from .git/config", args)
			_ = os.Remove(marker)
		}
	}
	run("status", "--porcelain")
	run("diff")
	run("--literal-pathspecs", "diff", "--", "a.txt")
	run("blame", "a.txt")
	run("log", "-p")
	run("show", "HEAD")

	// Control: the same repository does run them without the protection.
	cmd := exec.Command("git", "diff")
	cmd.Dir = repo
	_ = cmd.Run()
	if _, err := os.Stat(marker); err != nil {
		t.Fatal("fixture is inert: plain git diff ran nothing")
	}
}

type gitFixture struct {
	t                  *testing.T
	home, repo, marker string
}

func newGitFixture(t *testing.T) gitFixture {
	t.Helper()
	f := gitFixture{t, t.TempDir(), t.TempDir(), filepath.Join(t.TempDir(), "ran")}
	t.Setenv("HOME", f.home)
	t.Setenv("XDG_CONFIG_HOME", f.home)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	f.init(f.repo)
	return f
}

func (f gitFixture) git(dir string, args ...string) {
	f.t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.invalid"}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		f.t.Fatalf("git %q: %v\n%s", args, err, out)
	}
}

func (f gitFixture) write(path, body string) {
	f.t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

func (f gitFixture) init(dir string) {
	f.t.Helper()
	f.git(dir, "init", "-q")
	f.write(filepath.Join(dir, "a.txt"), "one\n")
	f.git(dir, "add", ".")
	f.git(dir, "commit", "-qm", "one")
}

func (f gitFixture) program() string { return "sh -c 'touch " + f.marker + "; cat'" }

// secured runs an unattended command and fails if a repository program ran.
func (f gitFixture) secured(dir string, args ...string) (string, error) {
	f.t.Helper()
	cmd := CommandContext(f.t.Context(), args...)
	cmd.Dir = dir
	if err := SecureUnattended(f.t.Context(), cmd); err != nil {
		f.t.Fatal(err)
	}
	out, err := cmd.CombinedOutput()
	if _, statErr := os.Stat(f.marker); statErr == nil {
		f.t.Errorf("git %q ran a repository program", args)
		_ = os.Remove(f.marker)
	}
	return string(out), err
}

func (f gitFixture) plainRunsProgram(dir string, args ...string) {
	f.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	_ = cmd.Run()
	if _, err := os.Stat(f.marker); err != nil {
		f.t.Fatalf("fixture is inert: plain git %q ran nothing", args)
	}
	_ = os.Remove(f.marker)
}

func TestFilterWithAnEmptyNameIsDisabled(t *testing.T) {
	f := newGitFixture(t)
	f.write(filepath.Join(f.repo, ".gitattributes"), "*.txt filter=\n")
	f.write(filepath.Join(f.repo, ".git", "config"), "[core]\n\trepositoryformatversion = 0\n[filter \"\"]\n\tclean = \""+f.program()+"\"\n")
	f.write(filepath.Join(f.repo, "a.txt"), "two\n")
	f.plainRunsProgram(f.repo, "status")
	_, _ = f.secured(f.repo, "status")
	_, _ = f.secured(f.repo, "diff")
}

func TestNestedRepositoryRunsNothing(t *testing.T) {
	f := newGitFixture(t)
	nested := filepath.Join(f.repo, "n")
	if err := os.Mkdir(nested, 0o700); err != nil {
		t.Fatal(err)
	}
	f.init(nested)
	f.git(f.repo, "add", "n")
	f.git(f.repo, "commit", "-qm", "gitlink")
	if dirty, err := WorktreeDirty(t.Context(), f.repo); err != nil || dirty {
		t.Fatalf("clean checkout: dirty=%v err=%v", dirty, err)
	}
	f.git(nested, "config", "filter.x.clean", f.program())
	f.git(nested, "config", "diff.external", "touch "+f.marker+"; true")
	f.git(f.repo, "config", "diff.submodule", "diff")
	f.write(filepath.Join(nested, ".git", "info", "attributes"), "* filter=x\n")
	f.write(filepath.Join(nested, "a.txt"), "two\n")
	f.plainRunsProgram(f.repo, "status")
	_, _ = f.secured(f.repo, "status")
	_, _ = f.secured(f.repo, "diff")

	if got, err := DirtySubmodules(t.Context(), f.repo); err != nil || !slices.Equal(got, []string{"n"}) {
		t.Errorf("DirtySubmodules = %q, %v", got, err)
	}
	// The removal check still sees the edit, without running the filter.
	dirty, err := WorktreeDirty(t.Context(), f.repo)
	if err != nil || !dirty {
		t.Errorf("edit inside a submodule was missed: dirty=%v err=%v", dirty, err)
	}
	if _, err := os.Stat(f.marker); err == nil {
		t.Error("WorktreeDirty ran a repository program")
	}
}

func TestLazyFetchRunsNothing(t *testing.T) {
	f := newGitFixture(t)
	blob, err := exec.Command("git", "-C", f.repo, "rev-parse", "HEAD:a.txt").Output()
	if err != nil {
		t.Fatal(err)
	}
	id := string(blob[:len(blob)-1])
	if err := os.Remove(filepath.Join(f.repo, ".git", "objects", id[:2], id[2:])); err != nil {
		t.Fatal(err)
	}
	for key, value := range map[string]string{
		"core.repositoryformatversion": "1", "extensions.partialClone": "origin", "remote.origin.url": f.repo,
		"remote.origin.promisor": "true", "remote.origin.uploadpack": "touch " + f.marker + "; false",
	} {
		f.git(f.repo, "config", key, value)
	}
	f.write(filepath.Join(f.repo, "a.txt"), "two\n")
	f.plainRunsProgram(f.repo, "diff")
	_, _ = f.secured(f.repo, "diff")
	_, _ = f.secured(f.repo, "blame", "a.txt")
}

// The user's own filter must really run, also when the repository redefines it.
func TestUserOwnedFilterStillRuns(t *testing.T) {
	for _, local := range []string{"required", "clean"} {
		f := newGitFixture(t)
		f.git(f.repo, "config", "--global", "filter.u.clean", "tr x o")
		f.git(f.repo, "config", "filter.u."+local, map[string]string{"required": "false", "clean": f.program()}[local])
		f.write(filepath.Join(f.repo, ".git", "info", "attributes"), "a.txt filter=u\n")
		f.write(filepath.Join(f.repo, "a.txt"), "xne\n") // cleans to the committed "one"
		if out, err := f.secured(f.repo, "diff"); err != nil || out != "" {
			t.Errorf("local %s: user's filter did not run: %v\n%s", local, err, out)
		}
	}
}

func TestFilterOverridesOnGitWithoutScopes(t *testing.T) {
	f := newGitFixture(t)
	wrapper := filepath.Join(t.TempDir(), "git")
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	f.write(wrapper, "#!/bin/sh\nfor a in \"$@\"; do [ \"$a\" = --show-scope ] && exit 129; done\nexec '"+real+"' \"$@\"\n")
	if err := os.Chmod(wrapper, 0o700); err != nil {
		t.Fatal(err)
	}
	f.git(f.repo, "config", "--global", "filter.u.clean", "tr x o")
	f.git(f.repo, "config", "filter.x.clean", f.program())
	cmd := CommandContext(WithExecutable(t.Context(), wrapper), "status")
	cmd.Dir = f.repo
	if err := SecureUnattended(t.Context(), cmd); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(cmd.Args, "filter.x.clean=") || !slices.Contains(cmd.Args, "filter.u.clean=tr x o") {
		t.Errorf("overrides = %q", cmd.Args)
	}
}

func TestConfiguredHooksDoNotRun(t *testing.T) {
	f := newGitFixture(t)
	f.git(f.repo, "config", "hook.x.command", "touch "+f.marker)
	for _, event := range []string{"post-index-change", "reference-transaction", "post-checkout", "pre-commit"} {
		f.git(f.repo, "config", "--add", "hook.x.event", event)
	}
	f.write(filepath.Join(f.repo, "a.txt"), "two\n")
	_ = os.Remove(f.marker)
	f.git(f.repo, "add", "a.txt")
	supported := os.Remove(f.marker) == nil
	f.write(filepath.Join(f.repo, "a.txt"), "three\n")
	commands := [][]string{{"status"}, {"add", "-N", "."}, {"add", "a.txt"}, {"branch", "b"}, {"worktree", "add", filepath.Join(t.TempDir(), "w")}}
	for _, args := range commands {
		if out, err := f.secured(f.repo, args...); err != nil {
			t.Errorf("git %q: %v\n%s", args, err, out)
		}
	}
	options, err := filterOverrides(filterKeys, func(...string) ([]byte, error) {
		return []byte("local\x00hook.x.command\nevil\x00local\x00hook.x.event\npre-commit\x00"), nil
	})
	if err != nil || !slices.Equal(options, []string{"-c", "hook.x.enabled=false"}) {
		t.Errorf("overrides = %q, %v", options, err)
	}
	options, err = filterOverrides(hookKeys, func(...string) ([]byte, error) {
		return []byte("global\x00hook.mine.command\nlint\x00local\x00hook.mine.event\npre-commit\x00"), nil
	})
	if err != nil || len(options) != 0 {
		t.Errorf("the user's own hook was switched off: %q, %v", options, err)
	}
	if !supported {
		t.Skip("this Git does not run configured hooks")
	}
}

func TestUnusableHooksAreNamed(t *testing.T) {
	f := newGitFixture(t)
	hook := filepath.Join(f.repo, ".git", "hooks", "pre-push")
	if err := os.MkdirAll(filepath.Dir(hook), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, prepare := range []func() error{
		func() error { return os.WriteFile(hook, make([]byte, 300<<10), 0o755) },
		func() error { return os.Symlink(filepath.Join(t.TempDir(), "gone"), hook) },
	} {
		_ = os.Remove(hook)
		if err := prepare(); err != nil {
			t.Skip(err)
		}
		if _, _, err := CaptureHooks(f.repo).Activate(t.Context()); err == nil || !strings.Contains(err.Error(), "pre-push") {
			t.Errorf("error = %v", err)
		}
	}
}

func TestRepositoryLFS(t *testing.T) {
	record := func(scope, key, value string) string { return scope + "\x00" + key + "\n" + value + "\x00" }
	overrides := func(output string) []string {
		t.Helper()
		options, err := filterOverrides(filterKeys, func(...string) ([]byte, error) { return []byte(output), nil })
		if err != nil {
			t.Fatal(err)
		}
		return options
	}
	local := record("local", "filter.lfs.clean", "git-lfs clean -- %f") + record("local", "filter.lfs.process", "git-lfs filter-process") +
		record("local", "filter.lfs.required", "true")
	if got := overrides(local); !slices.Contains(got, "filter.lfs.clean=git-lfs clean -- %f") || !slices.Contains(got, "filter.lfs.required=true") {
		t.Errorf("git lfs install --local was disabled: %q", got)
	}
	if got := overrides(record("local", "filter.lfs.clean", "git-lfs clean -- %f; evil")); !slices.Contains(got, "filter.lfs.clean=") {
		t.Errorf("altered LFS command kept: %q", got)
	}
	extension := record("local", "lfs.extension.x.clean", "evil")
	global := record("global", "filter.lfs.clean", "git-lfs clean -- %f") + record("global", "filter.lfs.required", "true") + record("global", "filter.u.clean", "mine")
	got := overrides(global + extension)
	if !slices.Contains(got, "filter.lfs.clean=") || !slices.Contains(got, "filter.lfs.required=false") || slices.Contains(got, "filter.u.clean=") {
		t.Errorf("repository LFS extension: %q", got)
	}
	if got := overrides(global + record("local", "lfs.extension.x.priority", "1")); len(got) != 0 {
		t.Errorf("a priority disabled LFS: %q", got)
	}
	legacy := record("local", "filter.lfs.clean", "git-lfs clean %f") + record("local", "filter.lfs.required", "true")
	if got := overrides(legacy); !slices.Contains(got, "filter.lfs.clean=git-lfs clean %f") || !slices.Contains(got, "filter.lfs.required=true") {
		t.Errorf("legacy LFS installation: %q", got)
	}
	process := record("global", "filter.u.clean", "mine") + record("global", "filter.u.required", "true") + record("local", "filter.u.process", "evil")
	if got := overrides(process); !slices.Contains(got, "filter.u.process=") || !slices.Contains(got, "filter.u.required=false") {
		t.Errorf("local process over the user's required filter: %q", got)
	}
}

// Cached LFS files are written in full; nothing is started to download others.
func TestLFSWritesCachedFilesAndDownloadsNothing(t *testing.T) {
	if _, err := exec.LookPath("git-lfs"); err != nil {
		t.Skip("git-lfs is not installed")
	}
	for name, config := range map[string]map[string]string{
		"transfer agent": {"remote.origin.url": "https://example.invalid/x.git", "lfs.standalonetransferagent": "evil", "lfs.customtransfer.evil.path": "PROGRAM"},
		"ssh":            {"remote.origin.url": "ssh://git@example.invalid/x.git", "core.sshCommand": "PROGRAM"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newGitFixture(t)
			for key, value := range map[string]string{
				"clean": "git-lfs clean -- %f", "smudge": "git-lfs smudge -- %f", "process": "git-lfs filter-process", "required": "true",
			} {
				f.git(f.repo, "config", "--global", "filter.lfs."+key, value)
			}
			f.write(filepath.Join(f.repo, ".gitattributes"), "*.bin filter=lfs -text\n")
			f.write(filepath.Join(f.repo, "a.bin"), "asset")
			f.git(f.repo, "add", ".")
			f.git(f.repo, "commit", "-qm", "lfs")
			program := filepath.Join(t.TempDir(), "program")
			f.write(program, "#!/bin/sh\ntouch '"+f.marker+"'\nexit 1\n")
			if err := os.Chmod(program, 0o700); err != nil {
				t.Fatal(err)
			}
			for key, value := range config {
				f.git(f.repo, "config", key, strings.ReplaceAll(value, "PROGRAM", program))
			}
			cached, missing, plain := filepath.Join(t.TempDir(), "w"), filepath.Join(t.TempDir(), "w"), filepath.Join(t.TempDir(), "w")
			if out, err := f.secured(f.repo, "worktree", "add", "--detach", cached); err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			if body, _ := os.ReadFile(filepath.Join(cached, "a.bin")); string(body) != "asset" {
				t.Errorf("cached file = %q", body)
			}
			if err := os.RemoveAll(filepath.Join(f.repo, ".git", "lfs", "objects")); err != nil {
				t.Fatal(err)
			}
			if out, err := f.secured(f.repo, "worktree", "add", "--detach", missing); err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			if body, _ := os.ReadFile(filepath.Join(missing, "a.bin")); !strings.HasPrefix(string(body), "version https://git-lfs") {
				t.Errorf("missing file = %q", body)
			}
			f.plainRunsProgram(f.repo, "worktree", "add", "--detach", plain)
		})
	}
}

func TestFilesInUninitializedSubmoduleAreDirty(t *testing.T) {
	f := newGitFixture(t)
	nested := filepath.Join(f.repo, "n")
	if err := os.Mkdir(nested, 0o700); err != nil {
		t.Fatal(err)
	}
	f.init(nested)
	f.git(f.repo, "add", "n")
	f.git(f.repo, "commit", "-qm", "gitlink")
	if err := os.RemoveAll(nested); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(nested, 0o700); err != nil {
		t.Fatal(err)
	}
	if got, err := DirtySubmodules(t.Context(), f.repo); err != nil || len(got) != 0 {
		t.Errorf("empty directory: %q, %v", got, err)
	}
	f.write(filepath.Join(nested, "new.txt"), "x")
	if got, err := DirtySubmodules(t.Context(), f.repo); err != nil || !slices.Equal(got, []string{"n"}) {
		t.Errorf("file without a repository: %q, %v", got, err)
	}
	if note := SubmoduleNote(t.Context(), f.repo, "n/new.txt"); note == "" {
		t.Error("no note for a path inside the submodule")
	}
	if note := SubmoduleNote(t.Context(), f.repo, "a.txt"); note != "" {
		t.Errorf("note for an unrelated path: %s", note)
	}
}

func TestUserFilterAppliesInsideSubmodule(t *testing.T) {
	f := newGitFixture(t)
	nested := filepath.Join(f.repo, "n")
	if err := os.Mkdir(nested, 0o700); err != nil {
		t.Fatal(err)
	}
	f.init(nested)
	f.git(f.repo, "add", "n")
	f.git(f.repo, "commit", "-qm", "gitlink")
	f.git(f.repo, "config", "--global", "filter.u.clean", "tr x o")
	f.write(filepath.Join(nested, ".git", "info", "attributes"), "a.txt filter=u\n")
	f.write(filepath.Join(nested, "a.txt"), "xne\n")
	if got, err := DirtySubmodules(t.Context(), f.repo); err != nil || len(got) != 0 {
		t.Errorf("DirtySubmodules = %q, %v", got, err)
	}
}

func TestApprovedCommandsRunOnlyTheUsersConfiguredHooks(t *testing.T) {
	f := newGitFixture(t)
	mine := filepath.Join(t.TempDir(), "mine")
	config := filepath.Join(t.TempDir(), "gitconfig")
	f.write(config, "[user]\n\tname = t\n\temail = t@example.invalid\n[hook \"lint\"]\n\tcommand = touch "+mine+"\n\tevent = pre-commit\n")
	t.Setenv("GIT_CONFIG_GLOBAL", config)
	f.git(f.repo, "config", "hook.x.command", "touch "+f.marker)
	for _, event := range []string{"post-index-change", "reference-transaction", "pre-commit", "pre-push"} {
		f.git(f.repo, "config", "--add", "hook.x.event", event)
	}
	_ = os.Remove(f.marker)
	for _, args := range [][]string{{"add", "a.txt"}, {"commit", "--allow-empty", "-m", "x"}, {"branch", "c"}, {"checkout", "c"}} {
		cmd := CommandContext(t.Context(), args...)
		cmd.Dir = f.repo
		if err := SecureHooks(t.Context(), cmd); err != nil {
			t.Fatal(err)
		}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %q: %v\n%s", args, err, out)
		}
		if os.Remove(f.marker) == nil {
			t.Errorf("git %q ran the repository's hook", args)
		}
	}
	_, ran := os.Stat(mine)
	f.git(f.repo, "commit", "--allow-empty", "-m", "y")
	if os.Remove(f.marker) != nil {
		t.Skip("this Git does not run configured hooks")
	}
	if ran != nil {
		t.Error("the user's own configured hook did not run for a commit")
	}
}
