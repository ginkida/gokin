//go:build !windows

package gitexec

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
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

func TestRepositoryLFS(t *testing.T) {
	record := func(scope, key, value string) string { return scope + "\x00" + key + "\n" + value + "\x00" }
	overrides := func(output string) []string {
		t.Helper()
		options, err := filterOverrides(func(...string) ([]byte, error) { return []byte(output), nil })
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
}

func TestUnattendedGitDownloadsNothing(t *testing.T) {
	cmd := CommandContext(t.Context(), "status")
	cmd.Dir = t.TempDir()
	if err := SecureUnattended(t.Context(), cmd); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"GIT_NO_LAZY_FETCH=1", "GIT_LFS_SKIP_SMUDGE=1"} {
		if !slices.Contains(cmd.Env, want) {
			t.Errorf("%s is not set", want)
		}
	}
}
