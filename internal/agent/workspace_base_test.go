package agent

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"gokin/internal/claudesources"
	"gokin/internal/tools"
)

func TestSubagentWorktreeBaseAndIsolatedApplyBack(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses Unix Git and Bash")
	}
	work := initGitRepo(t, map[string]string{"shared.txt": "original\n", "conflict.txt": "common\n"})
	git := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	put := func(dir, name, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	commit := func(dir, file, note string) string {
		t.Helper()
		git(dir, "add", "--", file)
		git(dir, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", note)
		return git(dir, "rev-parse", "HEAD")
	}

	temp := t.TempDir()
	remote := filepath.Join(temp, "remote.git")
	seed := filepath.Join(temp, "seed")
	git(temp, "clone", work, seed)
	put(work, "local.txt", "parent-only commit\n")
	commit(work, "local.txt", "local")
	put(work, "conflict.txt", "parent version\n")
	commit(work, "conflict.txt", "parent version")
	put(work, ".gitignore", "fixture.local\n")
	local := commit(work, ".gitignore", "ignore local fixture")
	put(work, "fixture.local", "local fixture\n")
	put(seed, "remote.txt", "remote-only commit\n")
	commit(seed, "remote.txt", "remote")
	put(seed, "conflict.txt", "remote version\n")
	remoteCommit := commit(seed, "conflict.txt", "remote version")
	git(temp, "clone", "--bare", seed, remote)
	git(work, "remote", "add", "origin", remote)

	registry := tools.NewRegistry()
	registry.MustRegister(tools.NewBashTool(work))
	registry.MustRegister(tools.NewReadTool(work))
	registry.MustRegister(tools.NewWriteTool(work))
	runner := NewRunner(t.Context(), nil, registry, work)
	runner.SetWorkspaceIsolationEnabled(true)
	types := NewAgentTypeRegistry()
	if err := types.RegisterDynamic("reader", "Reads files", []string{"read"}, "Read files"); err != nil {
		t.Fatal(err)
	}
	if err := types.RegisterDynamic("writer", "Writes files", []string{"read", "write"}, "Write files"); err != nil {
		t.Fatal(err)
	}
	explicit, err := DecodeClaudeSessionAgents([]byte(`{
		"worktree-writer": {"description":"Fixture writer","prompt":"Write","tools":["Write"],"isolation":"worktree"}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	types.SetClaudeSessionAgents(explicit, false)
	runner.SetTypeRegistry(types)

	newWorkspace := func(agentType string, base claudesources.WorktreeBaseRef, want string) *isolatedWorkspace {
		t.Helper()
		runner.SetWorkspaceBaseRef(base)
		child := runner.newConfiguredAgent(t.Context(), runner.snapshotAgentDeps(), agentType, 3, "", nil)
		if child.definitionError != nil || child.isolatedWorkspace == nil {
			t.Fatalf("%s isolation: %v", agentType, child.definitionError)
		}
		ws := child.isolatedWorkspace
		t.Cleanup(func() {
			if err := ws.Cleanup(); err != nil {
				t.Error(err)
			}
		})
		if ws.BaseCommit != want || git(ws.Root, "rev-parse", "HEAD") != want {
			t.Fatalf("%s base %q, want %q", agentType, ws.BaseCommit, want)
		}
		return ws
	}

	put(work, ".gitignore", "fixture.local\nextra.local\n")
	put(work, ".worktreeinclude", "*.local\n")
	put(work, "extra.local", "ignored in launch checkout only\n")
	head := newWorkspace("reader", claudesources.WorktreeBaseFresh, local)
	assertFileContent(t, filepath.Join(head.Root, "fixture.local"), "local fixture\n")
	assertFileContent(t, filepath.Join(head.Root, "local.txt"), "parent-only commit\n")
	writer := newWorkspace("writer", claudesources.WorktreeBaseFresh, local)
	assertFileContent(t, filepath.Join(writer.Root, "local.txt"), "parent-only commit\n")
	assertFileContent(t, filepath.Join(writer.Root, "fixture.local"), "local fixture\n")
	if _, err := os.Lstat(filepath.Join(writer.Root, "extra.local")); !os.IsNotExist(err) {
		t.Fatalf("apply-back injected a file that is not ignored by the child base: %v", err)
	}
	newWorkspace("bash", claudesources.WorktreeBaseFresh, local)
	if refs := git(work, "for-each-ref", "refs/remotes/origin/"); refs != "" {
		t.Fatalf("implicit isolation updated remote-tracking refs: %s", refs)
	}
	if err := os.Remove(filepath.Join(work, ".worktreeinclude")); err != nil {
		t.Fatal(err)
	}

	explicitHead := newWorkspace("worktree-writer", claudesources.WorktreeBaseHead, local)
	assertFileContent(t, filepath.Join(explicitHead.Root, "local.txt"), "parent-only commit\n")
	fresh := newWorkspace("worktree-writer", claudesources.WorktreeBaseFresh, remoteCommit)
	assertFileContent(t, filepath.Join(fresh.Root, "remote.txt"), "remote-only commit\n")
	if _, err := os.Stat(filepath.Join(fresh.Root, "local.txt")); !os.IsNotExist(err) {
		t.Fatalf("local.txt unexpectedly present in fresh worktree: %v", err)
	}
	if git(work, "rev-parse", "refs/remotes/origin/HEAD") != remoteCommit {
		t.Fatal("fresh did not refresh the remote tracking ref")
	}

	put(writer.Root, "shared.txt", "edited by isolated agent\n")
	previews, err := writer.ChangePreviews()
	if err != nil || len(previews) != 1 || previews[0].OldContent != "original\n" || previews[0].NewContent != "edited by isolated agent\n" {
		t.Fatalf("agent delta preview: %+v, %v", previews, err)
	}
	result, err := writer.ApplyBackFiles([]string{"shared.txt"})
	if err != nil || len(result.ChangedFiles) != 1 || result.ChangedFiles[0] != "shared.txt" {
		t.Fatalf("unexpected apply-back: %+v, %v", result, err)
	}
	assertFileContent(t, filepath.Join(work, "local.txt"), "parent-only commit\n")
	assertFileContent(t, filepath.Join(work, "shared.txt"), "edited by isolated agent\n")
	if _, err := os.Stat(filepath.Join(work, "remote.txt")); !os.IsNotExist(err) {
		t.Fatalf("remote baseline leaked into the parent checkout: %v", err)
	}
	put(work, "conflict.txt", "new parent version\n")
	put(writer.Root, "conflict.txt", "agent version\n")
	if _, err := writer.ApplyBackFiles([]string{"conflict.txt"}); err == nil {
		t.Fatal("expected a conflict applying the agent edit")
	}
	assertFileContent(t, filepath.Join(work, "conflict.txt"), "new parent version\n")
	if unmerged := git(work, "ls-files", "--unmerged"); unmerged != "" {
		t.Fatalf("apply-back left unmerged index entries: %s", unmerged)
	}
}
