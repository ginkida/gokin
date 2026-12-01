package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	backgroundstore "gokin/internal/background"
	"gokin/internal/gitexec"
	"gokin/internal/testkit"
	"gokin/internal/tools"
)

func TestBackgroundWorktreeLaunchAndRespawn(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses the Unix Git executable")
	}
	workspace, state := testkit.ResolvedTempDir(t), testkit.ResolvedTempDir(t)
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("/usr/bin/git", args...)
		cmd.Dir = workspace
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, output)
		}
	}
	git("init", "-qb", "main")
	git("-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "--allow-empty", "-qm", "base")
	git("update-ref", "refs/remotes/origin/main", "HEAD")
	git("symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main")
	if err := os.WriteFile(filepath.Join(workspace, "local.txt"), []byte("local commit\n"), 0600); err != nil {
		t.Fatal(err)
	}
	git("add", "local.txt")
	git("-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "local commit")
	config := `api: {active_provider: glm, glm_key: fixture-local-key}
model: {provider: glm, name: glm-5.3-flash, fallback_providers: []}
engine: {mode: tools}
context: {enable_auto_summary: false}
done_gate: {enabled: false}
memory: {enabled: false}
session_memory: {enabled: false}
session: {enabled: true, auto_load: false}
hooks: {enabled: false}
mcp: {enabled: false}
permission: {enabled: true, rules: {write: allow}}
`
	if err := os.WriteFile(filepath.Join(workspace, "launch.yaml"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	var requests atomic.Int32
	blocked := make(chan struct{}, 2)
	releaseRequests := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read provider request: %v", err)
			return
		}
		n := requests.Add(1)
		worktrees, gitErr := exec.Command("/usr/bin/git", "-C", workspace, "worktree", "list", "--porcelain").CombinedOutput()
		if n <= 10 && (gitErr != nil || !bytes.Contains(worktrees, []byte("locked "+backgroundGitLockPrefix))) {
			t.Errorf("background model request has no worktree lock: %s %v", worktrees, gitErr)
		}
		if n == 7 || n == 10 {
			blocked <- struct{}{}
			select {
			case <-r.Context().Done():
			case <-releaseRequests:
			}
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		emit := func(kind string, fields map[string]any) {
			fields["type"] = kind
			encoded, _ := json.Marshal(fields)
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", kind, encoded)
		}
		emit("message_start", map[string]any{"message": map[string]any{"id": fmt.Sprintf("background-%d", n), "role": "assistant", "content": []any{}, "usage": map[string]int{"input_tokens": 8}}})
		stop := "end_turn"
		if n == 1 || n == 3 || n == 5 || n == 8 {
			name, input := "read", map[string]string{"file_path": "created.txt"}
			if n == 1 {
				name, input = "write", map[string]string{"file_path": "created.txt", "content": "worktree fixture content\n"}
			} else if !bytes.Contains(body, []byte("Begin worktree fixture")) {
				t.Error("respawn did not restore the original conversation")
			}
			emit("content_block_start", map[string]any{"index": 0, "content_block": map[string]any{"type": "tool_use", "id": fmt.Sprintf("tool-%d", n), "name": name, "input": input}})
			stop = "tool_use"
		} else {
			if (n == 4 || n == 6 || n == 9) && !bytes.Contains(body, []byte("worktree fixture content")) {
				t.Error("respawn did not read the file in the worktree")
			}
			emit("content_block_start", map[string]any{"index": 0, "content_block": map[string]any{"type": "text", "text": ""}})
			emit("content_block_delta", map[string]any{"index": 0, "delta": map[string]string{"type": "text_delta", "text": "BACKGROUND_WORKTREE_OK"}})
		}
		emit("content_block_stop", map[string]any{"index": 0})
		emit("message_delta", map[string]any{"delta": map[string]string{"stop_reason": stop}, "usage": map[string]int{"output_tokens": 2}})
		emit("message_stop", map[string]any{})
	}))
	defer server.Close()
	defer close(releaseRequests)

	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	env := os.Environ()
	for key, value := range map[string]string{
		"GOKIN_TEST_AGENT_CALLER_CLI": "1", "XDG_DATA_HOME": state, "XDG_CONFIG_HOME": filepath.Join(state, "config"),
		"CLAUDE_CONFIG_DIR": filepath.Join(state, "claude"), "GOKIN_GLM_KEY": "fixture-local-key", "GOKIN_ENGINE_MODE": "tools",
		"GOKIN_PROVIDER_HEALTH_FILE": filepath.Join(state, "health.json"),
	} {
		env = replaceEnvironmentValue(env, key, value)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 80*time.Second)
	defer cancel()
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, binary, args...)
		tools.KillProcessGroupOnCancel(cmd)
		cmd.Dir, cmd.Env = workspace, env
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("%v: %v\n%s\n%s", args, err, out, stderr.String())
		}
		return string(out)
	}
	list := func() []backgroundstore.Job {
		t.Helper()
		var jobs []backgroundstore.Job
		if err := json.Unmarshal([]byte(run("agents", "--all", "--json")), &jobs); err != nil {
			t.Fatal(err)
		}
		return jobs
	}
	common := []string{"--config", "launch.yaml", "--base-url", server.URL, "--no-plugins", "--no-self-review", "--tools", "read,write", "--permission-mode", "acceptEdits"}
	run(append(append([]string{}, common...), "--settings", `{"worktree":{"baseRef":"head"}}`, "--bg", "-w", "--", "Begin worktree fixture")...)
	jobs := list()
	if len(jobs) != 1 {
		t.Fatalf("launch-directory job list: %+v", jobs)
	}
	first := jobs[0]
	if first.LaunchDir != workspace || filepath.Dir(first.WorkDir) != filepath.Join(workspace, ".claude", "worktrees") || !strings.HasPrefix(filepath.Base(first.WorkDir), "session-") {
		t.Fatalf("unexpected worktree job directories: %+v", first)
	}
	firstAdmin, _, err := gitexec.LinkedWorktreeDirectories(first.WorkDir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(firstAdmin, backgroundWorktreeRecord)); err != nil {
		t.Fatalf("new background launch did not record worktree retention: %v", err)
	}
	if content, err := os.ReadFile(filepath.Join(first.WorkDir, "local.txt")); err != nil || string(content) != "local commit\n" {
		t.Fatalf("worktree must contain the local commit: %q, %v", content, err)
	}
	run("logs", first.ID, "--follow")
	git("worktree", "lock", "--reason", "operator lock", first.WorkDir)
	git("worktree", "unlock", first.WorkDir)
	if result := run("result", first.ID, "--json"); !strings.Contains(result, "BACKGROUND_WORKTREE_OK") {
		t.Fatalf("unexpected result: %s", result)
	}
	if content, err := os.ReadFile(filepath.Join(first.WorkDir, "created.txt")); err != nil || string(content) != "worktree fixture content\n" {
		t.Fatalf("worktree write %q: %v", content, err)
	}
	if _, err := os.Stat(filepath.Join(workspace, "created.txt")); !os.IsNotExist(err) {
		t.Fatalf("write escaped to launch workspace: %v", err)
	}
	run(append(append([]string{"respawn", first.ID}, common...), "--", "Continue worktree fixture")...)
	jobs = list()
	if len(jobs) != 2 || jobs[0].ParentJobID != first.ID || jobs[0].SessionID != first.SessionID || jobs[0].WorkDir != first.WorkDir || jobs[0].LaunchDir != first.LaunchDir {
		t.Fatalf("unexpected respawn lineage: %+v", jobs)
	}
	run("logs", jobs[0].ID, "--follow")
	if result := run("result", jobs[0].ID, "--json"); !strings.Contains(result, "BACKGROUND_WORKTREE_OK") {
		t.Fatalf("unexpected respawn result: %s", result)
	}
	run(append(append([]string{}, common...), "--bg", "--resume", first.SessionID, "--", "Resume by session ID from the launch repository")...)
	jobs = list()
	if len(jobs) != 3 || jobs[0].WorkDir != first.WorkDir || jobs[0].LaunchDir != first.LaunchDir {
		t.Fatalf("background resume resolved a different workspace: %+v", jobs)
	}
	explicitResumeID := jobs[0].ID
	run("logs", explicitResumeID, "--follow")
	if jobs = list(); jobs[0].ID != explicitResumeID || jobs[0].SessionID != first.SessionID {
		t.Fatalf("background resume did not publish the original session: %+v", jobs)
	}
	var checkoutJobs []backgroundstore.Job
	if err := json.Unmarshal([]byte(run("agents", "--all", "--json", "--cwd", first.WorkDir)), &checkoutJobs); err != nil || len(checkoutJobs) != 3 {
		t.Fatalf("checkout job list: %+v, %v", checkoutJobs, err)
	}
	if requests.Load() != 6 {
		t.Fatalf("provider requests = %d, want 6", requests.Load())
	}
	startHeld := func(prompt string) backgroundstore.Job {
		t.Helper()
		run(append(append([]string{"respawn", first.ID}, common...), "--", prompt)...)
		select {
		case <-blocked:
		case <-ctx.Done():
			t.Fatal("background model request did not start")
		}
		return list()[0]
	}
	waitState := func(id, expected string) {
		t.Helper()
		for ctx.Err() == nil {
			for _, job := range list() {
				if job.ID == id && job.Terminal() {
					if job.State != expected {
						t.Fatalf("job %s ended in %s, want %s", id, job.State, expected)
					}
					return
				}
			}
			time.Sleep(25 * time.Millisecond)
		}
		t.Fatalf("job %s did not reach %s: %v", id, expected, ctx.Err())
	}
	killed := startHeld("Hold the worktree before abrupt exit")
	if out, err := exec.Command("/usr/bin/git", "-C", workspace, "worktree", "remove", "--force", first.WorkDir).CombinedOutput(); err == nil || !bytes.Contains(out, []byte("locked")) {
		t.Fatalf("Git did not protect the active worktree: %s %v", out, err)
	}
	process, err := os.FindProcess(killed.PID)
	if err != nil {
		t.Fatal(err)
	}
	if err := process.Kill(); err != nil {
		t.Fatal(err)
	}
	waitState(killed.ID, backgroundstore.StateInterrupted)
	run(append(append([]string{"respawn", first.ID}, common...), "--", "Recover the locked worktree")...)
	recovered := list()[0]
	run("logs", recovered.ID, "--follow")
	if result := run("result", recovered.ID, "--json"); !strings.Contains(result, "BACKGROUND_WORKTREE_OK") {
		t.Fatalf("recovery did not re-enter the worktree: %s", result)
	}
	stopped := startHeld("Hold the worktree before graceful stop")
	run("stop", stopped.ID)
	waitState(stopped.ID, backgroundstore.StateStopped)
	git("worktree", "lock", "--reason", "operator lock", first.WorkDir)
	git("worktree", "unlock", first.WorkDir)
	entries, err := os.ReadDir(filepath.Dir(first.WorkDir))
	if err != nil || len(entries) != 1 {
		t.Fatalf("worktree was selected more than once: %v, %v", entries, err)
	}
	clean, err := launchManagedWorktree(t.Context(), workspace, "expired-background", "head", true, true)
	if err != nil {
		t.Fatal(err)
	}
	ageBackgroundWorktree(t, clean)
	ageBackgroundWorktree(t, first.WorkDir)
	run(append(append([]string{}, common...), "--print", "--settings", `{"cleanupPeriodDays":1}`, "--", "Sweep old worktrees")...)
	if _, err := os.Stat(clean); !os.IsNotExist(err) {
		t.Fatalf("startup did not remove the expired clean checkout: %v", err)
	}
	if _, err := os.Stat(filepath.Join(first.WorkDir, "created.txt")); err != nil {
		t.Fatalf("startup removed the expired checkout with local work: %v", err)
	}
}

func ageBackgroundWorktree(t *testing.T, path string) string {
	t.Helper()
	admin, _, err := gitexec.LinkedWorktreeDirectories(path)
	if err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-72 * time.Hour)
	if err := os.Chtimes(filepath.Join(admin, backgroundWorktreeRecord), old, old); err != nil {
		t.Fatal(err)
	}
	return admin
}

func TestSweepBackgroundWorktreesPreservesActiveAndForegroundCheckouts(t *testing.T) {
	repo := testkit.ResolvedTempDir(t)
	git := func(cwd string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = cwd
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s %v", args, out, err)
		}
	}
	git(repo, "init", "-qb", "main")
	git(repo, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "--allow-empty", "-qm", "base")
	trees := map[string]string{}
	for _, name := range []string{"clean", "abandoned", "abandoned-dirty", "original-foreground", "reopened-foreground", "different-branch", "new-commit", "manual", "active", "recent"} {
		tree, err := launchManagedWorktree(t.Context(), repo, name, "head", true, name != "original-foreground")
		if err != nil {
			t.Fatal(err)
		}
		trees[name] = tree
		if name != "original-foreground" && name != "recent" {
			ageBackgroundWorktree(t, tree)
		}
	}
	for _, name := range []string{"abandoned", "abandoned-dirty"} {
		worker := &backgroundWorkerContext{id: backgroundstore.NewJobID(), launchDir: repo, workDir: trees[name]}
		if err := worker.claimWorktree(repo); err != nil {
			t.Fatal(err)
		}
		if err := worker.worktreeLease.Release(); err != nil {
			t.Fatal(err)
		}
		ageBackgroundWorktree(t, trees[name])
	}
	if err := os.WriteFile(filepath.Join(trees["abandoned-dirty"], "keep.txt"), []byte("local work\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := preserveForegroundWorktree(trees["reopened-foreground"]); err != nil {
		t.Fatal(err)
	}
	git(trees["different-branch"], "checkout", "-b", "another-branch")
	git(trees["new-commit"], "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "--allow-empty", "-qm", "local")
	git(repo, "worktree", "lock", "--reason", "operator lock", trees["manual"])
	admin := ageBackgroundWorktree(t, trees["active"])
	lease, err := backgroundstore.AcquireWorktreeLease(admin)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Release()

	sweepBackgroundWorktrees(t.Context(), repo, time.Now().Add(-24*time.Hour))
	for name, path := range trees {
		_, err := os.Stat(path)
		if name == "clean" || name == "abandoned" {
			if !os.IsNotExist(err) {
				t.Errorf("%s checkout was kept: %v", name, err)
			}
		} else if err != nil {
			t.Errorf("%s checkout was removed: %v", name, err)
		}
	}
	git(repo, "worktree", "lock", "--reason", "operator after sweep", trees["abandoned-dirty"])
}

func TestBackgroundWorktreeLockRecoversOnlyRecordedInactiveOwner(t *testing.T) {
	workspace := testkit.ResolvedTempDir(t)
	store, err := backgroundstore.NewStoreAt(testkit.ResolvedTempDir(t))
	if err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = workspace
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s %v", args, out, err)
		}
	}
	git("init", "-qb", "main")
	git("-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "--allow-empty", "-qm", "base")
	path, err := launchWorktree(t.Context(), workspace, "recover", "head", false)
	if err != nil {
		t.Fatal(err)
	}
	const owner = "bc630479-b9bd-4900-bba8-9ef21224c779"
	const successor = "5bb68f88-c217-47cc-a875-0b54d57229bb"
	if err := store.Create(backgroundstore.Job{ID: owner, State: backgroundstore.StateStarting, WorkDir: path, LaunchDir: workspace}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.MarkRunning(owner, os.Getpid()); err != nil {
		t.Fatal(err)
	}
	old := &backgroundWorkerContext{id: owner, workDir: path, launchDir: workspace, store: store}
	next := &backgroundWorkerContext{id: successor, workDir: path, launchDir: workspace, store: store}
	lease, err := store.AcquireWorkerLease(owner)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lease.Release() })
	if err := old.claimWorktree(workspace); err != nil {
		t.Fatal(err)
	}
	if err := next.claimWorktree(workspace); err == nil {
		t.Fatal("replaced the lock of a worker that still holds its lease")
	}
	if err := lease.Release(); err != nil {
		t.Fatal(err)
	}
	if err := old.worktreeLease.Release(); err != nil {
		t.Fatal(err)
	}
	if err := next.claimWorktree(workspace); err != nil {
		t.Fatal(err)
	}
	if err := old.unlockWorktree(); err == nil {
		t.Fatal("previous owner removed the replacement lock")
	}
	next.releaseWorktree()
	git("worktree", "lock", "--reason", "operator lock", path)
	if err := next.claimWorktree(workspace); err == nil {
		t.Fatal("replaced an operator lock")
	}
	git("worktree", "unlock", path)
}
