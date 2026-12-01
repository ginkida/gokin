package agent

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"gokin/internal/testkit"
	"gokin/internal/tools"
	"google.golang.org/genai"
)

const crashWorktreeFixture = "GOKIN_TEST_SUBAGENT_CRASH_WORKTREE"
const crashWorktreeStore = "GOKIN_TEST_SUBAGENT_CRASH_STORE"

func TestSubagentWorktreeProcessFixture(t *testing.T) {
	repo := os.Getenv(crashWorktreeFixture)
	if repo == "" {
		return
	}
	ws, err := prepareIsolatedWorkspace(t.Context(), repo, workspaceIsolationWorktree, "head")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ws.Cleanup() }()
	if err := os.WriteFile(filepath.Join(ws.Root, "retained.txt"), []byte("before interruption\n"), 0600); err != nil {
		t.Fatal(err)
	}
	store, err := NewAgentStore(os.Getenv(crashWorktreeStore))
	if err != nil {
		t.Fatal(err)
	}
	state := &agentWorktreeState{Path: ws.Root, BaseCommit: ws.BaseCommit}
	if err := store.SaveState(&AgentState{
		ID: "interrupted-worktree-agent", Type: AgentTypeGeneral, MaxTurns: 2, Worktree: state,
	}); err != nil {
		t.Fatal(err)
	}
	if err := json.NewEncoder(os.Stdout).Encode(state); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Minute)
}

func TestExplicitSubagentRecoversWorktreeAfterProcessExit(t *testing.T) {
	repo := initGitRepo(t, map[string]string{"tracked.txt": "base\n"})
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, executable, "-test.run=^TestSubagentWorktreeProcessFixture$")
	storeDir := t.TempDir()
	cmd.Env = append(os.Environ(), crashWorktreeFixture+"="+repo, crashWorktreeStore+"="+storeDir)
	cmd.Stderr = os.Stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()
	var state agentWorktreeState
	if err := json.NewDecoder(bufio.NewReader(stdout)).Decode(&state); err != nil {
		t.Fatalf("receive checkout from child: %v", err)
	}
	t.Cleanup(func() {
		if _, err := os.Stat(state.Path); err == nil {
			_, _ = exec.Command("git", "-C", repo, "worktree", "unlock", state.Path).CombinedOutput()
			runGit(t, repo, "worktree", "remove", "--force", state.Path)
			_ = os.RemoveAll(filepath.Dir(state.Path))
		}
	})
	if _, err := restoreAgentWorktree(t.Context(), repo, &state); !errors.Is(err, errAgentRunFileLeaseBusy) {
		t.Fatalf("live child must hold the checkout lease: %v", err)
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err == nil {
		t.Fatal("fixture should exit abnormally")
	}
	store, err := NewAgentStore(storeDir)
	if err != nil {
		t.Fatal(err)
	}
	model := &runLeaseTestClient{MockClient: testkit.NewMockClient().EnqueueText("Fixture continuation")}
	runner := NewRunner(t.Context(), model, tools.NewRegistry(), repo)
	runner.SetStore(store)
	id, err := runner.Resume(t.Context(), "interrupted-worktree-agent", "Continue the interrupted fixture")
	if err != nil {
		t.Fatal(err)
	}
	result, ok := runner.GetResult(id)
	if !ok || !result.IsSuccess() || result.Metadata["isolated_workspace_dir"] != state.Path {
		t.Fatalf("resume failed to retain the interrupted checkout: %+v", result)
	}
	assertFileContent(t, filepath.Join(state.Path, "retained.txt"), "before interruption\n")
	runGit(t, repo, "worktree", "lock", "--reason", fmt.Sprintf("%spid=%d run=operator", agentWorktreeLockPrefix, os.Getpid()), state.Path)
	if _, err := restoreAgentWorktree(t.Context(), repo, &state); err == nil {
		t.Fatal("a manual lock resembling an application lock was removed")
	}
	runGit(t, repo, "worktree", "unlock", state.Path)
}

func TestReadOnlySubagentDoesNotCopyWorkspaceAfterIncludeError(t *testing.T) {
	base := initGitRepo(t, map[string]string{"tracked.txt": "original\n"})
	if err := os.WriteFile(filepath.Join(base, ".worktreeinclude"), make([]byte, (1<<20)+1), 0600); err != nil {
		t.Fatal(err)
	}
	ws, err := prepareReadOnlyIsolatedWorkspace(t.Context(), base, "head")
	if ws != nil {
		t.Cleanup(func() { _ = ws.Cleanup() })
	}
	if ws != nil || !errors.Is(err, errWorkspaceIncludes) {
		t.Fatalf("worktree include error should stop read-only workspace creation: ws=%+v err=%v", ws, err)
	}
}

func TestExplicitSubagentWorktreeKeepsChangesAndResumes(t *testing.T) {
	base := initGitRepo(t, map[string]string{"tracked.txt": "original\n", ".gitignore": "fixture.local\n", ".worktreeinclude": "fixture.local\n"})
	if err := os.WriteFile(filepath.Join(base, "fixture.local"), []byte("fixture include\n"), 0600); err != nil {
		t.Fatal(err)
	}
	registry := tools.NewRegistry()
	registry.MustRegister(tools.NewWriteTool(base))
	runner := NewRunner(t.Context(), nil, registry, base)
	types := NewAgentTypeRegistry()
	definitions, err := DecodeClaudeSessionAgents([]byte(`{
		"writer": {"description":"Fixture writer","prompt":"Write","tools":["Write"],"isolation":"worktree"}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	types.SetClaudeSessionAgents(definitions, false)
	runner.SetTypeRegistry(types)

	for _, change := range []string{"clean", "untracked", "commit"} {
		t.Run(change, func(t *testing.T) {
			child := runner.newConfiguredAgent(t.Context(), runner.snapshotAgentDeps(), "writer", 2, "", nil)
			if child.definitionError != nil || child.isolatedWorkspace == nil {
				t.Fatalf("explicit worktree failed: %v", child.definitionError)
			}
			path := child.workDir
			if _, err := exec.Command("git", "-C", base, "worktree", "remove", "--force", path).CombinedOutput(); err == nil {
				t.Fatal("Git removed a running subagent's worktree")
			}
			assertFileContent(t, filepath.Join(path, "fixture.local"), "fixture include\n")
			if change != "clean" {
				t.Cleanup(func() { runGit(t, base, "worktree", "remove", "--force", path) })
				writer, ok := child.registry.Get("write")
				if !ok {
					t.Fatal("child is missing its configured write tool")
				}
				parentWrite, err := writer.Execute(t.Context(), map[string]any{"file_path": filepath.Join(base, "note.txt"), "content": "unexpected\n"})
				if err != nil || parentWrite.Success {
					t.Fatalf("parent write was not denied: %+v %v", parentWrite, err)
				}
				result, err := writer.Execute(t.Context(), map[string]any{"file_path": filepath.Join(path, "note.txt"), "content": "child only\n"})
				if err != nil || !result.Success {
					t.Fatalf("child write: %+v %v", result, err)
				}
				if change == "commit" {
					runGit(t, path, "add", "--", "note.txt")
					runGit(t, path, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "-m", "child commit")
				}
			}

			result := &AgentResult{Status: AgentStatusCompleted, Completed: true}
			if err := runner.finalizeAgentWorkspace(child, result); err != nil {
				t.Fatal(err)
			}
			if change == "clean" {
				if _, err := os.Stat(path); !os.IsNotExist(err) || result.Metadata["isolated_workspace_cleaned"] != true {
					t.Fatalf("clean worktree remains: %v, %+v", err, result.Metadata)
				}
				return
			}

			if result.Metadata["isolated_workspace_dir"] != path || result.Metadata["isolated_workspace_retained"] != true {
				t.Fatalf("missing retained worktree: %+v", result.Metadata)
			}
			if _, err := os.Stat(filepath.Join(base, "note.txt")); !os.IsNotExist(err) {
				t.Fatalf("child changes escaped into parent: %v", err)
			}
			storeDir := t.TempDir()
			store, err := NewAgentStore(storeDir)
			if err != nil {
				t.Fatal(err)
			}
			if err := store.Save(child); err != nil {
				t.Fatal(err)
			}
			reopened, err := NewAgentStore(storeDir)
			if err != nil {
				t.Fatal(err)
			}
			mock := &runLeaseTestClient{MockClient: testkit.NewMockClient().EnqueueText("Continuation complete")}
			mock.OnSend = func(_ context.Context) {
				out, err := exec.Command("git", "-C", base, "worktree", "list", "--porcelain").CombinedOutput()
				if err != nil || !strings.Contains(string(out), "locked gokin-subagent ") {
					t.Errorf("resumed worktree has no active lock: %s %v", out, err)
				}
			}
			restarted := NewRunner(t.Context(), mock, registry, base)
			restarted.SetTypeRegistry(types)
			restarted.SetStore(reopened)
			id, err := restarted.Resume(t.Context(), child.ID, "Continue in the same worktree.")
			if err != nil || id != child.ID {
				t.Fatalf("resume id=%q, error=%v", id, err)
			}
			resumed, ok := restarted.GetResult(id)
			if !ok || !resumed.IsSuccess() || resumed.Metadata["isolated_workspace_dir"] != path {
				t.Fatalf("resume workspace result = %+v", resumed)
			}
			assertFileContent(t, filepath.Join(path, "note.txt"), "child only\n")
			loaded, err := reopened.Load(id)
			if err != nil {
				t.Fatal(err)
			}
			otherBase := initGitRepo(t, map[string]string{"other.txt": "separate repo\n"})
			other := NewRunner(t.Context(), nil, registry, otherBase)
			other.SetTypeRegistry(types)
			rejected := other.newRestoredAgent(t.Context(), other.snapshotAgentDeps(), loaded, nil)
			if rejected.definitionError == nil || rejected.isolatedWorkspace != nil || rejected.GetState().Worktree.Path != path {
				t.Fatalf("foreign worktree was accepted or its binding was lost: %v", rejected.definitionError)
			}
			runGit(t, base, "worktree", "lock", "--reason", "operator lock", path)
			rejected = restarted.newRestoredAgent(t.Context(), restarted.snapshotAgentDeps(), loaded, nil)
			if rejected.definitionError == nil || rejected.isolatedWorkspace != nil {
				t.Fatalf("resume over a manual Git lock was accepted: %v", rejected.definitionError)
			}
			out, err := exec.Command("git", "-C", base, "worktree", "list", "--porcelain").CombinedOutput()
			if err != nil || !strings.Contains(string(out), "locked operator lock") {
				t.Fatalf("manual lock was changed: %s %v", out, err)
			}
			runGit(t, base, "worktree", "unlock", path)
		})
	}
}

func TestExplicitSubagentWorktreeFailsWithoutGit(t *testing.T) {
	runner := NewRunner(t.Context(), nil, tools.NewRegistry(), t.TempDir())
	types := NewAgentTypeRegistry()
	definitions, err := DecodeClaudeSessionAgents([]byte(`{
		"reader": {"description":"Reader","prompt":"Read","isolation":"worktree"}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	types.SetClaudeSessionAgents(definitions, false)
	runner.SetTypeRegistry(types)
	child := runner.newConfiguredAgent(t.Context(), runner.snapshotAgentDeps(), "reader", 2, "", nil)
	if child.definitionError == nil || child.isolatedWorkspace != nil {
		t.Fatalf("missing Git should fail before delegation: %v", child.definitionError)
	}
}

func TestExplicitSubagentWorktreeBashUsesChildCheckout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses Unix Bash")
	}
	base := initGitRepo(t, map[string]string{"tracked.txt": "original\n"})
	base, err := filepath.EvalSymlinks(base)
	if err != nil {
		t.Fatal(err)
	}
	registry := tools.NewRegistry()
	bash := tools.NewBashTool(base)
	bash.SetSandboxEnabled(false)
	registry.MustRegister(bash)
	runner := NewRunner(t.Context(), nil, registry, base)
	types := NewAgentTypeRegistry()
	definitions, err := DecodeClaudeSessionAgents([]byte(`{
		"shell": {"description":"Fixture shell","prompt":"Run Bash","tools":["Bash"],"isolation":"worktree"}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	types.SetClaudeSessionAgents(definitions, false)
	runner.SetTypeRegistry(types)
	child := runner.newConfiguredAgent(t.Context(), runner.snapshotAgentDeps(), "shell", 2, "", nil)
	if child.definitionError != nil || child.isolatedWorkspace == nil {
		t.Fatalf("explicit worktree failed: %v", child.definitionError)
	}
	t.Cleanup(func() {
		if err := child.isolatedWorkspace.releaseWorktreeLock(); err != nil {
			t.Error(err)
		}
		runGit(t, base, "worktree", "remove", "--force", child.workDir)
		if err := os.RemoveAll(filepath.Dir(child.workDir)); err != nil {
			t.Error(err)
		}
	})
	result := child.executeTool(t.Context(), &genai.FunctionCall{ID: "shell-write", Name: "bash",
		Args: map[string]any{"command": "pwd; echo 'child only' > relative.txt"}})
	if !result.Success || !strings.Contains(result.Content, child.workDir+"\n") {
		t.Errorf("Bash did not execute in %q: %+v", child.workDir, result)
	}
	if _, err := os.Stat(filepath.Join(base, "relative.txt")); !os.IsNotExist(err) {
		t.Errorf("relative Bash write reached launch checkout: %v", err)
	}
	assertFileContent(t, filepath.Join(child.workDir, "relative.txt"), "child only\n")
}
