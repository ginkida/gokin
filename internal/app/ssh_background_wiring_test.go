package app

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"gokin/internal/config"
	"gokin/internal/tasks"
	"gokin/internal/tools"
)

// The ssh tool documents run_in_background in its schema, its description and
// a worked example — but the builder only ever wired the task manager into
// bash, so every attempt returned "background tasks not configured" since the
// feature shipped. Start a background task through a local fake SSH executable
// and verify that the app's shared task manager owns it. Validation ordering
// must not stand in for evidence that a task was actually created.
//
// Also pins the seam itself: every background-capable tool is bound in ONE
// place, so a task started anywhere is visible to /tasks, task_output and
// kill_shell.
func TestInitIntegrationsWiresSSHBackgroundTasks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture requires Unix")
	}
	dir := t.TempDir()
	program := filepath.Join(dir, "ssh")
	if err := os.WriteFile(program, []byte("#!/bin/sh\nfor arg do\n if [ \"$arg\" = -G ]; then printf 'hostname example.invalid\\nuser fixture\\nport 22\\n'; exit 0; fi\ndone\nprintf '%s' \"$arg\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	b := &Builder{
		cfg:         config.DefaultConfig(),
		ctx:         context.Background(),
		workDir:     dir,
		registry:    tools.DefaultRegistry(dir),
		taskManager: tasks.NewManager(dir),
	}
	t.Cleanup(b.taskManager.CancelAll)

	b.wireBackgroundTaskTools()

	sshTool, ok := b.registry.Get("ssh")
	if !ok {
		t.Fatal("ssh tool missing from the registry")
	}
	t.Cleanup(sshTool.(*tools.SSHTool).Cleanup)
	res, err := sshTool.Execute(context.Background(), map[string]any{
		"host":              "example.invalid",
		"command":           "echo hi",
		"remote_workdir":    "/shared repo",
		"run_in_background": true,
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !res.Success {
		t.Fatalf("SSH background start failed: %s", res.Error)
	}
	id := res.Data.(map[string]any)["task_id"].(string)
	task, ok := b.taskManager.Get(id)
	if !ok {
		t.Fatal("SSH task was not owned by the app's task manager")
	}
	select {
	case <-task.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("fake SSH task did not finish")
	}
	if task.GetStatus() != tasks.StatusCompleted || task.GetOutput() != "cd '/shared repo' || exit $?\necho hi" {
		t.Fatalf("shared SSH task result: %+v", task.GetInfo())
	}
}
