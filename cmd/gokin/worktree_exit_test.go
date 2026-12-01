package main

import (
	"bytes"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"gokin/internal/gitexec"
	"gokin/internal/testkit"
)

func TestForegroundWorktreeExit(t *testing.T) {
	for _, test := range []struct {
		label, name, input                          string
		dirty, concurrent, editAtPrompt, wantPrompt bool
		wantRemoved                                 bool
	}{
		{label: "clean unnamed", wantRemoved: true},
		{label: "clean named default keep", name: "trial", input: "\n", wantPrompt: true},
		{label: "clean named remove", name: "trial", input: "remove\n", wantPrompt: true, wantRemoved: true},
		{label: "dirty default keep", dirty: true, input: "\n", wantPrompt: true},
		{label: "dirty remove", dirty: true, input: "remove\n", wantPrompt: true, wantRemoved: true},
		{label: "dirty changes after prompt", dirty: true, input: "remove\n", wantPrompt: true, editAtPrompt: true},
		{label: "another foreground session", concurrent: true},
	} {
		t.Run(test.label, func(t *testing.T) {
			repo := testkit.ResolvedTempDir(t)
			git := func(args ...string) string {
				t.Helper()
				cmd := exec.CommandContext(t.Context(), "git", args...)
				cmd.Dir = repo
				out, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("git %v: %s %v", args, out, err)
				}
				return strings.TrimSpace(string(out))
			}
			git("init", "-qb", "main")
			git("-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "--allow-empty", "-qm", "base")
			var created gitexec.CreatedWorktree
			path, err := launchManagedWorktreeWithOwnership(t.Context(), repo, test.name, "head", true, false, &created)
			if err != nil {
				t.Fatal(err)
			}
			work, err := openForegroundWorktree(path)
			if err != nil || !created.Owns(work.checkout) {
				t.Fatalf("open worktree: %v", err)
			}
			defer work.release()
			if test.concurrent {
				borrower, err := openForegroundWorktree(path)
				if err != nil || borrower.lease == nil {
					t.Fatalf("open second foreground session: %v", err)
				}
				defer borrower.release()
			}
			file := filepath.Join(path, "new.txt")
			if test.dirty {
				if err := os.WriteFile(file, []byte("old\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			var input io.Reader = strings.NewReader(test.input)
			if test.editAtPrompt {
				input = worktreeExitReader(func(p []byte) (int, error) {
					if err := os.WriteFile(file, []byte("new\n"), 0600); err != nil {
						t.Fatal(err)
					}
					return copy(p, test.input), nil
				})
			}
			var out bytes.Buffer
			work.finish(t.Context(), created, test.name, "fixture-session", input, &out)
			if strings.Contains(out.String(), "[keep/REMOVE]") != test.wantPrompt {
				t.Fatalf("unexpected prompt: %q", out.String())
			}
			if test.concurrent && !strings.Contains(out.String(), "Another session") {
				t.Fatalf("missing shared checkout notice: %q", out.String())
			}
			_, err = os.Stat(path)
			branch := git("branch", "--list", created.Creation().Branch)
			if test.wantRemoved {
				if !os.IsNotExist(err) || branch != "" {
					t.Fatalf("did not remove checkout and branch: %v, %q, %q", err, branch, out.String())
				}
			} else if err != nil || branch == "" || !strings.Contains(out.String(), "fixture-session") {
				t.Fatalf("checkout or resume notice missing: %v, %q, %q", err, branch, out.String())
			}
		})
	}
}

type worktreeExitReader func([]byte) (int, error)

func (read worktreeExitReader) Read(p []byte) (int, error) {
	return read(p)
}
