//go:build unix

package claudesources

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestLocalSettingsPathsAcrossCheckoutAndWorktree(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is unavailable")
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repo, linked, unrelated := filepath.Join(root, "main checkout"), filepath.Join(root, "linked checkout"), filepath.Join(root, "unrelated")
	nested := filepath.Join(repo, "one", "two")
	for _, dir := range []string{nested, unrelated} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	git := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", append([]string{
			"-C", repo, "-c", "core.hooksPath=" + os.DevNull, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid",
		}, args...)...)
		for _, entry := range os.Environ() {
			if !strings.HasPrefix(entry, "GIT_") {
				cmd.Env = append(cmd.Env, entry)
			}
		}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("init", "-q")
	git("commit", "--allow-empty", "--no-gpg-sign", "-qm", "fixture")
	git("worktree", "add", "-qb", "settings-fixture", linked)
	nestedLinked := filepath.Join(linked, "below")
	if err := os.MkdirAll(nestedLinked, 0o700); err != nil {
		t.Fatal(err)
	}
	settings := func(dir string) string { return filepath.Join(dir, ".claude", localSettingsName) }
	check := func(dir string, want ...string) {
		t.Helper()
		if got := LocalSettingsPaths(dir); !slices.Equal(got, want) {
			t.Errorf("LocalSettingsPaths(%q) = %q, want %q", dir, got, want)
		}
	}
	check(repo, settings(repo))
	check(nested, settings(nested), settings(repo))
	check(linked, settings(linked), settings(repo))
	check(nestedLinked, settings(nestedLinked), settings(repo))
	check(unrelated, settings(unrelated))

	// Copying another worktree's marker does not establish Git membership.
	registeredMarker, err := os.ReadFile(filepath.Join(linked, ".git"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(unrelated, ".git"), registeredMarker, 0o600); err != nil {
		t.Fatal(err)
	}
	check(unrelated, settings(unrelated))

	t.Setenv("HOME", repo)
	check(nested, settings(nested))
	check(linked, settings(linked))
	t.Setenv("HOME", root)
	if err := os.Symlink(unrelated, filepath.Join(repo, ".claude")); err != nil {
		t.Fatal(err)
	}
	check(nested, settings(nested))
	check(linked, settings(linked))
}
