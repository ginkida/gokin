package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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
	"gokin/internal/chat"
	"gokin/internal/gitexec"
	"gokin/internal/testkit"
)

func TestBackgroundHookWorktreeLaunchResumeAndReplacement(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses a Unix command hook")
	}
	root := testkit.ResolvedTempDir(t)
	launch, checkout := filepath.Join(root, "launch"), filepath.Join(root, "hook checkout")
	for _, dir := range []string{launch, checkout} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	config := `api: {active_provider: glm, glm_key: fixture-local-key}
model: {provider: glm, name: glm-5.3-flash, fallback_providers: []}
engine: {mode: tools}
context: {enable_auto_summary: false}
done_gate: {enabled: false}
memory: {enabled: false}
session_memory: {enabled: false}
session: {enabled: true, auto_load: false}
hooks: {enabled: true}
mcp: {enabled: false}
permission: {enabled: true, rules: {write: allow}}
`
	configPath := filepath.Join(launch, "launch.yaml")
	if err := os.WriteFile(configPath, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	var requests atomic.Int32
	var hookRequests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		if r.URL.Path == "/create-worktree" {
			hookRequests.Add(1)
			if err := os.WriteFile(filepath.Join(launch, "hook-input"), body, 0600); err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"hookSpecificOutput":{"hookEventName":"WorktreeCreate","worktreePath":"../hook checkout"}}`)
			return
		}
		n := requests.Add(1)
		if n > 1 && !bytes.Contains(body, []byte("Begin custom background worktree")) {
			t.Error("background resume lost original prompt")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		emit := func(kind string, fields map[string]any) {
			fields["type"] = kind
			encoded, _ := json.Marshal(fields)
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", kind, encoded)
		}
		id := fmt.Sprintf("custom-background-%d", n)
		emit("message_start", map[string]any{"message": map[string]any{"id": id, "role": "assistant", "content": []any{}, "usage": map[string]int{"input_tokens": 8}}})
		stop := "end_turn"
		if n%2 == 1 {
			name, input := "read", map[string]string{"file_path": "created.txt"}
			if n == 1 {
				name, input["content"] = "write", "hook checkout content\n"
			}
			emit("content_block_start", map[string]any{"index": 0, "content_block": map[string]any{"type": "tool_use", "id": id, "name": name, "input": input}})
			stop = "tool_use"
		} else {
			if n >= 4 {
				var request struct {
					Messages []struct {
						Content json.RawMessage `json:"content"`
					} `json:"messages"`
				}
				if err := json.Unmarshal(body, &request); err != nil {
					t.Error(err)
				}
				want := "hook checkout content"
				if n == 8 {
					want = "hook checkout content from launcher"
				}
				lastCall := fmt.Sprintf("custom-background-%d", n-1)
				matched := false
				for _, message := range request.Messages {
					var blocks []struct {
						Type      string          `json:"type"`
						ToolUseID string          `json:"tool_use_id"`
						Content   json.RawMessage `json:"content"`
					}
					if json.Unmarshal(message.Content, &blocks) == nil {
						for _, block := range blocks {
							if block.Type == "tool_result" && block.ToolUseID == lastCall && bytes.Contains(block.Content, []byte(want)) {
								matched = true
							}
						}
					}
				}
				if !matched {
					t.Errorf("read %s did not return %q", lastCall, want)
				}
			}
			emit("content_block_start", map[string]any{"index": 0, "content_block": map[string]any{"type": "text", "text": ""}})
			emit("content_block_delta", map[string]any{"index": 0, "delta": map[string]string{"type": "text_delta", "text": "CUSTOM_BACKGROUND_OK"}})
		}
		emit("content_block_stop", map[string]any{"index": 0})
		emit("message_delta", map[string]any{"delta": map[string]string{"stop_reason": stop}, "usage": map[string]int{"output_tokens": 4}})
		emit("message_stop", map[string]any{})
	}))
	defer server.Close()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	env := os.Environ()
	for key, value := range map[string]string{
		"GOKIN_TEST_AGENT_CALLER_CLI": "1", "XDG_DATA_HOME": filepath.Join(root, "data"),
		"XDG_CONFIG_HOME": filepath.Join(root, "config"), "CLAUDE_CONFIG_DIR": filepath.Join(root, "claude"),
		"GOKIN_GLM_KEY": "fixture-local-key", "GOKIN_ENGINE_MODE": "tools",
		"GOKIN_PROVIDER_HEALTH_FILE": filepath.Join(root, "health.json"),
	} {
		env = replaceEnvironmentValue(env, key, value)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 80*time.Second)
	defer cancel()
	call := func(args ...string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, executable, args...)
		cmd.Dir, cmd.Env = launch, env
		return cmd.CombinedOutput()
	}
	run := func(args ...string) string {
		t.Helper()
		out, err := call(args...)
		if err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}
		return string(out)
	}
	wait := func(wantJobs int, workDir string) backgroundstore.Job {
		t.Helper()
		list := func() []backgroundstore.Job {
			var jobs []backgroundstore.Job
			out := run("agents", "--all", "--json")
			if err := json.Unmarshal([]byte(out), &jobs); err != nil || len(jobs) != wantJobs {
				t.Fatalf("list of %d expected jobs: %s, %v", wantJobs, out, err)
			}
			return jobs
		}
		job := list()[0]
		run("logs", job.ID, "--follow")
		if out := run("result", job.ID, "--json"); !strings.Contains(out, "CUSTOM_BACKGROUND_OK") {
			t.Fatalf("result: %s", out)
		}
		// The resumed worker resolves and publishes its session ID during startup.
		job = list()[0]
		if job.WorkDir != workDir || (workDir == checkout && (job.LaunchDir != launch || job.HookWorktree == nil)) ||
			(workDir == launch && (job.LaunchDir != "" || job.HookWorktree != nil)) {
			t.Fatalf("unexpected background workspace: %+v", job)
		}
		return job
	}
	common := []string{"--config", configPath, "--base-url", server.URL, "--no-plugins", "--no-self-review", "--tools", "read,write", "--permission-mode", "acceptEdits"}
	settings := fmt.Sprintf(`{"hooks":{"WorktreeCreate":[{"hooks":[{"type":"http","url":%q}]}]}}`, server.URL+"/create-worktree")
	run(append(append([]string{}, common...), "--settings", settings, "--bg", "-w", "fixture/custom", "--", "Begin custom background worktree")...)
	first := wait(1, checkout)
	if data, err := os.ReadFile(filepath.Join(checkout, "created.txt")); err != nil || string(data) != "hook checkout content\n" {
		t.Fatalf("checkout write: %q, %v", data, err)
	}
	if _, err := os.Lstat(filepath.Join(launch, "created.txt")); !os.IsNotExist(err) {
		t.Fatalf("write escaped into launch directory: %v", err)
	}
	run(append(append([]string{"respawn", first.ID}, common...), "--", "Respawn in the custom worktree")...)
	if next := wait(2, checkout); next.ParentJobID != first.ID || next.SessionID != first.SessionID {
		t.Fatalf("respawn identity changed: %+v", next)
	}
	resume := append(append([]string{}, common...), "--bg", "--resume", first.SessionID, "--", "Resume from the original directory")
	run(resume...)
	if next := wait(3, checkout); next.SessionID != first.SessionID {
		t.Fatalf("resume identity changed: %+v", next)
	}
	payload, err := os.ReadFile(filepath.Join(launch, "hook-input"))
	var input map[string]string
	if hookRequests.Load() != 1 || err != nil || json.Unmarshal(payload, &input) != nil ||
		input["session_id"] != first.SessionID || input["name"] != "fixture/custom" || input["cwd"] != launch {
		t.Fatalf("expected one hook call with launch and session identity: %q (%v)", payload, err)
	}
	if err := os.Rename(checkout, checkout+"-original"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(checkout, 0700); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{resume, append(append([]string{"respawn", first.ID}, common...), "--", "Refuse replacement checkout")} {
		if out, err := call(args...); err == nil || !strings.Contains(string(out), "hook-created") {
			t.Fatalf("replacement checkout accepted: %v\n%s", err, out)
		}
	}
	if requests.Load() != 6 {
		t.Fatalf("model requests = %d, want 6", requests.Load())
	}
	if err := os.Remove(checkout); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(launch, "created.txt"), []byte("hook checkout content from launcher\n"), 0600); err != nil {
		t.Fatal(err)
	}
	run(resume...)
	fallback := wait(4, launch)
	if fallback.SessionID != first.SessionID || requests.Load() != 8 {
		t.Fatalf("missing-worktree resume did not preserve the session: %+v", fallback)
	}
}

func TestBackgroundHookWorktreeLeases(t *testing.T) {
	root := testkit.ResolvedTempDir(t)
	store, err := backgroundstore.NewStoreAt(filepath.Join(root, "jobs"))
	if err != nil {
		t.Fatal(err)
	}
	launch := filepath.Join(root, "launch")
	plain := filepath.Join(root, "plain")
	linked := filepath.Join(root, "linked")
	for _, dir := range []string{launch, plain} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	git := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = launch
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("init", "-qb", "main")
	git("-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "--allow-empty", "-qm", "base")
	git("worktree", "add", "--detach", linked, "HEAD")
	for _, checkout := range []string{plain, linked} {
		t.Run(filepath.Base(checkout), func(t *testing.T) {
			binding, err := chat.NewHookWorktreeBinding(launch, checkout)
			if err != nil {
				t.Fatal(err)
			}
			job := backgroundstore.Job{ID: backgroundstore.NewJobID(), WorkDir: checkout, LaunchDir: launch, HookWorktree: binding}
			worker := backgroundWorkerContext{id: job.ID, workDir: checkout, launchDir: launch, hookWorktree: binding, store: store}
			if err := worker.claimWorktree(launch); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(worker.releaseWorktree)
			if err := reserveBackgroundJobWorktree(store, launch, &job); !errors.Is(err, backgroundstore.ErrWorkerLeaseBusy) {
				t.Fatalf("second worker reservation = %v", err)
			}
			if checkout == linked {
				admin, _, err := gitexec.LinkedWorktreeDirectories(checkout)
				if err != nil {
					t.Fatal(err)
				}
				if lock, err := readBackgroundGitLock(admin); err != nil || !strings.HasPrefix(lock, backgroundGitLockPrefix) {
					t.Fatalf("native Git lock = %q, %v", lock, err)
				}
				if _, err := os.Lstat(filepath.Join(admin, backgroundWorktreeRecord)); !os.IsNotExist(err) {
					t.Fatalf("hook-owned checkout has a managed retention record: %v", err)
				}
			}
			worker.releaseWorktree()
			if err := reserveBackgroundJobWorktree(store, checkout, &job); err != nil {
				t.Fatalf("reserve after release: %v", err)
			}
		})
	}
}
