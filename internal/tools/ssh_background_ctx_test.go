//go:build unix

package tools

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"gokin/internal/tasks"
)

// The long-deferred ssh-background ctx bug: executeBackground passed the
// caller's per-tool ctx straight into the task manager, and Task.Start derives
// its exec context from it — so the executor cancelling the tool ctx (which it
// does the moment the result returns) killed the just-started background ssh
// seconds after "Started background SSH task". The bash Start path has carried
// the WithoutCancel detach since it was written; ssh now mirrors it.
func TestSSHBackgroundTaskSurvivesToolContextCancel(t *testing.T) {
	// Fake `ssh` on PATH: never connects anywhere, just sleeps like a live
	// remote command would.
	dir := t.TempDir()
	fake := filepath.Join(dir, "ssh")
	if err := os.WriteFile(fake, []byte("#!/bin/sh\nfor arg do\n if [ \"$arg\" = -G ]; then printf 'hostname example.invalid\\nuser tester\\nport 22\\n'; exit 0; fi\ndone\nsleep 5\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	mgr := tasks.NewManager(t.TempDir())
	t.Cleanup(mgr.CancelAll)

	tool := NewSSHTool()
	t.Cleanup(tool.Cleanup)
	tool.SetTaskManager(mgr)

	ctx, cancel := context.WithCancel(context.Background())
	res, err := tool.Execute(ctx, map[string]any{
		"host": "example.invalid", "user": "tester",
		"command": "echo hi", "run_in_background": true,
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !res.Success {
		t.Fatalf("background start failed: %s / %s", res.Content, res.Error)
	}
	data, _ := res.Data.(map[string]any)
	taskID, _ := data["task_id"].(string)
	if taskID == "" {
		t.Fatalf("no task_id in result data: %#v", res.Data)
	}

	// The executor cancels the per-tool ctx right after the result returns.
	cancel()
	time.Sleep(300 * time.Millisecond)

	task, ok := mgr.Get(taskID)
	if !ok {
		t.Fatal("task vanished from the manager")
	}
	if got := task.GetStatus(); got != tasks.StatusRunning {
		t.Fatalf("background task status = %v after tool-ctx cancel, want still Running (the ctx-kill bug)", got)
	}
	// Explicit stop still works — the task owns its own cancelFunc.
	if err := mgr.Cancel(taskID); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
}

func TestSSHBackgroundPreservesConnectionOptions(t *testing.T) {
	for _, explicitKey := range []bool{false, true} {
		name := "default_identities"
		if explicitKey {
			name = "explicit_key"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			fake := filepath.Join(dir, "ssh")
			if err := os.WriteFile(fake, []byte("#!/bin/sh\nfor arg do\n if [ \"$arg\" = -G ]; then printf 'hostname example.invalid\\nuser tester\\nport 2222\\n'; exit 0; fi\ndone\nprintf '%s\\n' \"$@\"\n"), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			manager := tasks.NewManager(dir)
			t.Cleanup(manager.CancelAll)
			tool := NewSSHTool()
			t.Cleanup(tool.Cleanup)
			tool.SetTaskManager(manager)
			args := map[string]any{
				"host": "example.invalid", "user": "tester", "port": 2222,
				"command": "printf '$HOME'", "timeout": 17, "run_in_background": true,
			}
			want := []string{"-T", "-o", "Hostname=example.invalid", "-p", "2222", "-l", "tester"}
			if explicitKey {
				key := filepath.Join(dir, "deploy key")
				args["key_path"] = key
				want = append(want, "-i", key)
			}
			want = append(want, "-o", "ConnectTimeout=17", "--", "example.invalid", "printf '$HOME'")
			result, err := tool.Execute(t.Context(), args)
			if err != nil || !result.Success {
				t.Fatalf("start background SSH: %+v %v", result, err)
			}
			data, ok := result.Data.(map[string]any)
			if !ok {
				t.Fatalf("missing task data: %+v", result)
			}
			taskID, _ := data["task_id"].(string)
			task, ok := manager.Get(taskID)
			if !ok {
				t.Fatalf("missing background task %q", taskID)
			}
			select {
			case <-task.Done():
			case <-time.After(5 * time.Second):
				t.Fatal("fake SSH did not complete")
			}
			if task.GetStatus() != tasks.StatusCompleted {
				t.Fatalf("SSH failed: %+v", task.GetInfo())
			}
			got := strings.Split(strings.TrimSuffix(task.GetOutput(), "\n"), "\n")
			for _, enforced := range []string{"StrictHostKeyChecking=yes", "BatchMode=yes", "ControlMaster=no", "ControlPath=none"} {
				if !strings.Contains(task.GetOutput(), enforced+"\n") {
					t.Fatalf("background SSH lost mandatory policy %s", enforced)
				}
			}
			for len(got) > 0 && got[0] != "-T" {
				got = got[1:]
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("background SSH arguments:\n got %#v\nwant %#v", got, want)
			}
			deadline := time.After(time.Second)
			for {
				if _, err := os.Stat(filepath.Dir(task.Program)); os.IsNotExist(err) {
					break
				}
				select {
				case <-deadline:
					t.Fatal("background SSH policy directory leaked after task completion")
				case <-time.After(time.Millisecond):
				}
			}
		})
	}
}

func TestSSHBackgroundPreservesConfigHelperEnvironment(t *testing.T) {
	dir := t.TempDir()
	program := filepath.Join(dir, "ssh")
	script := "#!/bin/sh\nfor arg do\n if [ \"$arg\" = -G ]; then printf 'hostname example.invalid\\nuser tester\\nport 22\\n'; exit 0; fi\ndone\nprintf '%s' \"$GOKIN_TEST_CUSTOM_AGENT\"\n"
	if err := os.WriteFile(program, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GOKIN_TEST_CUSTOM_AGENT", filepath.Join(dir, "custom-agent.sock"))
	manager := tasks.NewManager(dir)
	defer manager.CancelAll()
	tool := NewSSHTool()
	defer tool.Cleanup()
	tool.SetTaskManager(manager)
	result, err := tool.Execute(t.Context(), map[string]any{"host": "example.invalid", "command": "true", "run_in_background": true})
	if err != nil || !result.Success {
		t.Fatalf("background launch failed: %v %s", err, result.Error)
	}
	task, _ := manager.Get(result.Data.(map[string]any)["task_id"].(string))
	select {
	case <-task.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("background helper did not exit")
	}
	if got := task.GetOutput(); got != os.Getenv("GOKIN_TEST_CUSTOM_AGENT") {
		t.Fatal("background SSH used a different configuration-helper environment than preflight")
	}
}
