package main

import (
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
	"testing"
	"time"

	backgroundstore "gokin/internal/background"
	"gokin/internal/chat"
	"gokin/internal/testkit"
)

func TestBackgroundRemoveHookCheckout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses a Unix shell hook")
	}
	root := testkit.ResolvedTempDir(t)
	t.Setenv("XDG_DATA_HOME", filepath.Join(root, "data"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(root, "claude"))
	store, err := backgroundstore.NewStore()
	if err != nil {
		t.Fatal(err)
	}
	history, err := chat.NewHistoryManager()
	if err != nil {
		t.Fatal(err)
	}
	launch := filepath.Join(root, "launch")
	if err := os.MkdirAll(filepath.Join(launch, ".claude"), 0700); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(root, "config.yaml")
	config := fmt.Sprintf("hooks:\n  enabled: true\n  trusted_workspaces: [%q]\n", launch)
	if err := os.WriteFile(configPath, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, command, setup string
		wantJob, wantDir     bool
	}{
		{name: "removed", command: "rmdir"},
		{name: "success-keeps-directory", command: "true", wantDir: true},
		{name: "error-after-removal", command: "rmdir-error"},
		{name: "error-keeps-job", command: "exit 7", wantJob: true, wantDir: true},
		{name: "http-removes-checkout", command: "http-204"},
		{name: "http-error-keeps-job", command: "http-503", wantJob: true, wantDir: true},
		{name: "no-hook", wantJob: true, wantDir: true},
		{name: "nonempty", command: "rmdir", setup: "write", wantJob: true, wantDir: true},
		{name: "replacement", command: "rmdir", setup: "replace", wantJob: true, wantDir: true},
		{name: "dangling-symlink", command: "rmdir", setup: "symlink", wantJob: true, wantDir: true},
		{name: "already-removed", command: "rmdir", setup: "missing"},
		{name: "other-job-active", command: "rmdir", setup: "active", wantJob: true, wantDir: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(root, tc.name)
			if err := os.Mkdir(path, 0700); err != nil {
				t.Fatal(err)
			}
			binding, err := chat.NewHookWorktreeBinding(launch, path)
			if err != nil {
				t.Fatal(err)
			}
			job := makeFinishedRemoveJob(t, store, launch, path, binding)
			snapshot := &chat.SessionState{ID: job.SessionID, WorkDir: path, HookWorktree: binding, StartTime: time.Now()}
			if err := history.SaveFullState(snapshot); err != nil {
				t.Fatal(err)
			}
			inputPath := filepath.Join(root, tc.name+".input")
			command := tc.command
			switch command {
			case "rmdir":
				command = fmt.Sprintf("rmdir %q", path)
			case "rmdir-error":
				command = fmt.Sprintf("rmdir %q && exit 7", path)
			}
			settings := map[string]any{}
			if command != "" {
				handler := map[string]string{"type": "command", "command": fmt.Sprintf("cat > %q; %s", inputPath, command)}
				if strings.HasPrefix(command, "http-") {
					server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						payload, err := io.ReadAll(r.Body)
						if err != nil {
							t.Error(err)
							w.WriteHeader(http.StatusInternalServerError)
							return
						}
						if err := os.WriteFile(inputPath, payload, 0600); err != nil {
							t.Error(err)
						}
						if command == "http-503" {
							w.WriteHeader(http.StatusServiceUnavailable)
							return
						}
						if err := os.Remove(path); err != nil {
							t.Error(err)
							w.WriteHeader(http.StatusInternalServerError)
							return
						}
						w.WriteHeader(http.StatusNoContent)
					}))
					defer server.Close()
					handler = map[string]string{"type": "http", "url": server.URL}
				}
				settings["hooks"] = map[string]any{"WorktreeRemove": []any{map[string]any{
					"matcher": "^ignored$", "hooks": []any{handler},
				}}}
			}
			data, err := json.Marshal(settings)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(launch, ".claude", "settings.json"), data, 0600); err != nil {
				t.Fatal(err)
			}
			switch tc.setup {
			case "write":
				if err := os.WriteFile(filepath.Join(path, "work"), []byte("keep"), 0600); err != nil {
					t.Fatal(err)
				}
			case "replace", "symlink", "missing":
				if err := os.Rename(path, path+"-original"); err != nil {
					t.Fatal(err)
				}
				if tc.setup == "replace" {
					if err := os.Mkdir(path, 0700); err != nil {
						t.Fatal(err)
					}
				} else if tc.setup == "symlink" {
					if err := os.Symlink(path+"-absent", path); err != nil {
						t.Fatal(err)
					}
				}
			case "active":
				other := backgroundstore.Job{ID: backgroundstore.NewJobID(), State: backgroundstore.StateStarting, WorkDir: path, LaunchDir: launch}
				if err := store.Create(other); err != nil {
					t.Fatal(err)
				}
			}
			cmd := newRootCommand()
			cmd.SetArgs([]string{"rm", job.ID[:8], "--config", configPath, "--no-plugins"})
			if err := cmd.ExecuteContext(t.Context()); (err != nil) != tc.wantJob {
				t.Fatalf("remove result %v, want job=%t", err, tc.wantJob)
			}
			if _, err := store.Load(job.ID); (err == nil) != tc.wantJob {
				t.Fatalf("job read %v, want job=%t", err, tc.wantJob)
			}
			if _, err := os.Lstat(path); (err == nil) != tc.wantDir {
				t.Fatalf("checkout: %v, want directory=%t", err, tc.wantDir)
			}
			if _, err := history.LoadFull(job.SessionID); err != nil {
				t.Fatalf("conversation lost: %v", err)
			}
			payload, err := os.ReadFile(inputPath)
			if tc.command != "" && tc.setup == "" {
				var input map[string]string
				if err != nil || json.Unmarshal(payload, &input) != nil || input["cwd"] != launch ||
					input["worktree_path"] != path || input["session_id"] != job.SessionID || input["hook_event_name"] != "WorktreeRemove" {
					t.Fatalf("unexpected WorktreeRemove input: %s (%v)", payload, err)
				}
				if _, err := os.Stat(input["transcript_path"]); err != nil {
					t.Fatalf("snapshot path: %v", err)
				}
			} else if !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("unexpected WorktreeRemove invocation: %s (%v)", payload, err)
			}
		})
	}
}

func TestBackgroundRemoveManagedCheckout(t *testing.T) {
	root := testkit.ResolvedTempDir(t)
	t.Setenv("XDG_DATA_HOME", filepath.Join(root, "data"))
	repo := filepath.Join(root, "repo")
	if err := os.Mkdir(repo, 0700); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = repo
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-qb", "main")
	git("-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "--allow-empty", "-qm", "base")
	store, err := backgroundstore.NewStore()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"clean", "dirty", "preexisting", "new-commit", "replacement"} {
		t.Run(name, func(t *testing.T) {
			checkout, err := launchManagedWorktree(t.Context(), repo, name, "head", false, name != "preexisting")
			if err != nil {
				t.Fatal(err)
			}
			switch name {
			case "dirty":
				if err := os.WriteFile(filepath.Join(checkout, "unsaved"), []byte("work"), 0600); err != nil {
					t.Fatal(err)
				}
			case "new-commit":
				git("-C", checkout, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "--allow-empty", "-qm", "new work")
			}
			job := makeFinishedRemoveJob(t, store, repo, checkout, nil)
			if name == "replacement" {
				git("worktree", "remove", checkout)
				git("branch", "-D", "worktree-"+name)
				if _, err := launchManagedWorktree(t.Context(), repo, name, "head", false, true); err != nil {
					t.Fatal(err)
				}
			}
			cmd := newRootCommand()
			cmd.SetArgs([]string{"rm", job.ID})
			wantJob := name == "dirty" || name == "new-commit" || name == "replacement"
			if err := cmd.ExecuteContext(t.Context()); (err != nil) != wantJob {
				t.Fatalf("remove result: %v, want job=%t", err, wantJob)
			}
			if _, err := store.Load(job.ID); (err == nil) != wantJob {
				t.Fatalf("job read: %v", err)
			}
			if _, err := os.Stat(checkout); (err == nil) != (name != "clean") {
				t.Fatalf("checkout: %v", err)
			}
			if got := git("branch", "--list", "worktree-"+name); !strings.Contains(got, "worktree-"+name) {
				t.Fatalf("lost branch: %s", got)
			}
		})
	}
}

func makeFinishedRemoveJob(t *testing.T, store *backgroundstore.Store, launch, checkout string, binding *chat.HookWorktreeBinding) backgroundstore.Job {
	t.Helper()
	job := backgroundstore.Job{
		ID: backgroundstore.NewJobID(), SessionID: backgroundstore.NewJobID(), State: backgroundstore.StateStarting,
		WorkDir: checkout, LaunchDir: launch, HookWorktree: binding,
	}
	if binding == nil {
		if err := reserveBackgroundWorktree(&job); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Create(job); err != nil {
		t.Fatal(err)
	}
	finished, err := store.Finish(job.ID, backgroundstore.StateSucceeded, 0)
	if err != nil {
		t.Fatal(err)
	}
	return finished
}
