package gitexec

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWorktreeRemovalWithSubmodules(t *testing.T) {
	for _, scenario := range []struct {
		name, want string
		archive    bool
		dirty      bool
	}{
		{name: "uninitialized"},
		{name: "initialized after approval", archive: true},
		{name: "initialized", archive: true},
		{name: "hook preserves branch", archive: true},
		{name: "retained local ref", archive: true},
		{name: "nested clean", archive: true},
		{name: "nested changes", archive: true, dirty: true},
		{name: "nested index", archive: true, dirty: true},
		{name: "local commit", archive: true, dirty: true},
		{name: "ignored file", archive: true, dirty: true},
		{name: "deinitialized", archive: true},
		{name: "unexpected files", want: "Could not verify submodule"},
		{name: "redirected metadata", want: "Could not verify submodule"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			repo, source, checkout := filepath.Join(root, "repo"), filepath.Join(root, "source"), filepath.Join(root, "checkout")
			makeWorktreeFixtureRepository(t, source)
			makeWorktreeFixtureRepository(t, repo)
			if strings.HasPrefix(scenario.name, "nested ") {
				nested := filepath.Join(root, "nested")
				makeWorktreeFixtureRepository(t, nested)
				fixtureGit(t, source, "-c", "protocol.file.allow=always", "submodule", "add", "--", nested, "inner")
				fixtureGit(t, source, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "add nested module")
			}
			const module = "deps/module"
			fixtureGit(t, repo, "-c", "protocol.file.allow=always", "submodule", "add", "--", source, module)
			fixtureGit(t, repo, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "add submodule")
			base := fixtureGit(t, repo, "rev-parse", "HEAD")
			const branch = "worktree-submodule"
			fixtureGit(t, repo, "worktree", "add", "-qb", branch, checkout, base)
			owned, err := IdentifyCreatedWorktree(t.Context(), checkout, filepath.Join(repo, ".git"), base, branch)
			if err != nil {
				t.Fatal(err)
			}
			if scenario.name == "initialized after approval" {
				approved, err := owned.PreviewDiscard(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				fixtureGit(t, checkout, "-c", "protocol.file.allow=always", "submodule", "update", "--init", "--recursive")
				if result, err := owned.RemoveDiscarded(t.Context(), approved, func() bool { return true }); err == nil || result.Removed {
					t.Fatalf("stale approval removed an initialized submodule: %+v, %v", result, err)
				}
			} else if scenario.name != "uninitialized" && scenario.name != "unexpected files" {
				fixtureGit(t, checkout, "-c", "protocol.file.allow=always", "submodule", "update", "--init", "--recursive")
			}
			modulePath := filepath.Join(checkout, filepath.FromSlash(module))
			var protectedRef string
			switch scenario.name {
			case "retained local ref":
				fixtureGit(t, modulePath, "switch", "-qc", "private")
				fixtureGit(t, modulePath, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "--allow-empty", "-qm", "private commit")
				protectedRef = fixtureGit(t, modulePath, "rev-parse", "HEAD")
				fixtureGit(t, modulePath, "switch", "--detach", "HEAD^")
			case "nested changes":
				if err := os.WriteFile(filepath.Join(modulePath, "inner", "private.ignored"), []byte("local"), 0600); err != nil {
					t.Fatal(err)
				}
			case "nested index":
				file := filepath.Join(modulePath, "inner", "tracked")
				if err := os.WriteFile(file, []byte("stage one\n"), 0600); err != nil {
					t.Fatal(err)
				}
				fixtureGit(t, filepath.Dir(file), "add", "tracked")
			case "local commit":
				fixtureGit(t, modulePath, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "--allow-empty", "-qm", "private commit")
				protectedRef = fixtureGit(t, modulePath, "rev-parse", "HEAD")
			case "ignored file", "unexpected files":
				if err := os.WriteFile(filepath.Join(modulePath, "private.ignored"), []byte("local"), 0600); err != nil {
					t.Fatal(err)
				}
			case "deinitialized":
				fixtureGit(t, checkout, "submodule", "deinit", "--", module)
			case "redirected metadata":
				if err := os.WriteFile(filepath.Join(modulePath, ".git"), []byte("gitdir: "+filepath.Join(source, ".git")+"\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if scenario.want != "" {
				if _, err := owned.PreviewDiscard(t.Context()); err == nil || !strings.Contains(err.Error(), scenario.want) {
					t.Fatalf("discard lacked submodule diagnosis %q: %v", scenario.want, err)
				}
			}
			var result WorktreeRemoval
			if scenario.name == "hook preserves branch" {
				hooked, err := IdentifyHookWorktreeRemoval(t.Context(), checkout)
				if err != nil {
					t.Fatal(err)
				}
				result.SubmoduleArchive, err = hooked.Remove(t.Context(), nil)
				if err != nil {
					t.Fatal(err)
				}
				result.Removed = true
				if tip := fixtureGit(t, repo, "rev-parse", "refs/heads/"+branch); tip != base {
					t.Fatalf("hook cleanup changed branch tip to %s", tip)
				}
			} else if scenario.dirty {
				if clean, err := owned.Remove(t.Context()); err != nil || clean.Removed || !clean.SubmoduleChanges() {
					t.Fatalf("clean removal accepted dirty state or lost the diagnosis: %+v, %v", clean, err)
				}
				approval := func() bool { return true }
				preview, err := owned.PreviewDiscard(t.Context())
				if err != nil || !preview.Summary.SubmoduleChanges() {
					t.Fatalf("dirty submodule preview: %+v, %v", preview, err)
				}
				if scenario.name == "nested index" {
					file := filepath.Join(modulePath, "inner", "tracked")
					if err := os.WriteFile(file, []byte("stage two\n"), 0600); err != nil {
						t.Fatal(err)
					}
					fixtureGit(t, filepath.Dir(file), "add", "tracked")
					if err := os.WriteFile(file, []byte("stage one\n"), 0600); err != nil {
						t.Fatal(err)
					}
					if stale, err := owned.RemoveDiscarded(t.Context(), preview, approval); err == nil || stale.Removed {
						t.Fatal("discard accepted a changed nested index")
					}
					preview, err = owned.PreviewDiscard(t.Context())
					if err != nil {
						t.Fatal(err)
					}
				}
				result, err = owned.RemoveDiscarded(t.Context(), preview, approval)
				if err != nil {
					t.Fatal(err)
				}
			} else {
				result, err = owned.Remove(t.Context())
			}
			if err != nil || result.Removed != (scenario.want == "") || !strings.Contains(result.SubmoduleIssue, scenario.want) {
				t.Fatalf("removal = %+v, %v", result, err)
			}
			if (result.SubmoduleArchive != "") != scenario.archive {
				t.Fatalf("unexpected submodule archive: %q", result.SubmoduleArchive)
			}
			if scenario.archive {
				archived := filepath.Join(result.SubmoduleArchive, "modules", filepath.FromSlash(module))
				if _, err := os.Stat(filepath.Join(archived, "objects")); err != nil {
					t.Fatalf("archived submodule objects: %v", err)
				}
				if protectedRef != "" {
					refName := "refs/heads/private"
					if scenario.name == "local commit" {
						refName = "HEAD"
					}
					ref := fixtureGit(t, repo, "--git-dir="+archived, "--work-tree="+repo, "rev-parse", refName)
					if ref != protectedRef {
						t.Fatalf("archive lost private ref %s", protectedRef)
					}
					fixtureGit(t, repo, "--git-dir="+archived, "--work-tree="+repo, "cat-file", "-e", protectedRef+"^{commit}")
				}
			}
			if _, err := os.Stat(checkout); (err == nil) != (scenario.want != "") {
				t.Fatalf("checkout status: %v", err)
			}
		})
	}
}
