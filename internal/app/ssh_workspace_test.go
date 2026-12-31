package app

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"gokin/internal/commands"
	"gokin/internal/config"
	"gokin/internal/ssh"
	"gokin/internal/tasks"
	"gokin/internal/testkit"
	"gokin/internal/tools"
)

func TestSSHWorkspacePersistsAndChecksDestinationOnResume(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture requires Unix")
	}
	t.Setenv("HOME", testkit.ResolvedTempDir(t))
	t.Setenv("XDG_DATA_HOME", testkit.ResolvedTempDir(t))
	dir := testkit.ResolvedTempDir(t)
	program := filepath.Join(dir, "ssh")
	installFixture := func(port int) {
		t.Helper()
		body := fmt.Sprintf("#!/bin/sh\nfor arg do\n if [ \"$arg\" = -G ]; then printf 'hostname node.example.invalid\\nuser fixture\\nport %d\\n'; exit 0; fi\ndone\nprintf '%%s' \"$arg\"\n", port)
		if err := os.WriteFile(program, []byte(body), 0700); err != nil {
			t.Fatal(err)
		}
	}
	installFixture(2222)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	handler := commands.NewHandler()
	newApp := func() (*App, *tasks.Manager) {
		t.Helper()
		b := &Builder{
			cfg:         config.DefaultConfig(),
			ctx:         t.Context(),
			options:     BuildOptions{Bare: true},
			workDir:     dir,
			registry:    tools.DefaultRegistry(dir),
			taskManager: tasks.NewManager(dir),
			mainClient:  testkit.NewMockClient(),
		}
		if err := b.initSession(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(b.contextManager.Close)
		b.wireBackgroundTaskTools()
		t.Cleanup(b.taskManager.CancelAll)
		registered, _ := b.registry.Get("ssh")
		t.Cleanup(registered.(*tools.SSHTool).Cleanup)
		if b.sessionManager == nil {
			t.Fatal("session storage was not initialized")
		}
		return &App{config: b.cfg, session: b.session, sessionManager: b.sessionManager,
			registry: b.registry, commandHandler: handler}, b.taskManager
	}
	runCommand := func(a *App, command string) string {
		t.Helper()
		name, args, ok := handler.Parse(command)
		if !ok {
			t.Fatalf("command not recognized: %s", command)
		}
		result, err := handler.Execute(t.Context(), name, args, a)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}

	first, _ := newApp()
	if result := runCommand(first, `/ssh-workspace build "/shared repo"`); !strings.Contains(result, "fixture@node.example.invalid:2222") {
		t.Fatal(result)
	}
	id := first.session.GetID()
	resumed, taskManager := newApp()
	state, _, err := resumed.sessionManager.LoadSession(id)
	if err != nil {
		t.Fatal(err)
	}
	if len(state.History) != 0 || !state.HasResumableContent() {
		t.Fatal("the selected workspace should be resumable before the first prompt")
	}
	if err := resumed.ResumeSession(id); err != nil {
		t.Fatal(err)
	}
	if result := runCommand(resumed, "/ssh-workspace"); !strings.Contains(result, `"/shared repo"`) {
		t.Fatal(result)
	}
	_, prompt, description, handled, err := resumed.headlessSlashCommand(t.Context(), "/ssh-workspace")
	if err != nil || !handled || prompt != "" || !strings.Contains(description, `"/shared repo"`) {
		t.Fatalf("headless workspace inspection: handled=%t, prompt=%q, output=%q, err=%v", handled, prompt, description, err)
	}
	tool, _ := resumed.registry.Get("ssh")
	info, err := tool.Execute(t.Context(), map[string]any{"action": "workspace"})
	if err != nil || !info.Success {
		t.Fatalf("workspace lookup: %+v, %v", info, err)
	}
	args := info.Data.(map[string]any)
	args["command"] = "pwd"
	args["run_in_background"] = true
	result, err := tool.Execute(t.Context(), args)
	if err != nil || !result.Success {
		t.Fatalf("bound SSH command: %+v, %v", result, err)
	}
	task, ok := taskManager.Get(result.Data.(map[string]any)["task_id"].(string))
	if !ok {
		t.Fatal("missing background SSH task")
	}
	select {
	case <-task.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("fake SSH task did not finish")
	}
	if task.GetStatus() != tasks.StatusCompleted || task.GetOutput() != "cd '/shared repo' || exit $?\npwd" {
		t.Fatalf("background command: %+v", task.GetInfo())
	}
	installFixture(2223)
	result, err = tool.Execute(t.Context(), args)
	if err != nil || result.Success || !strings.Contains(result.Error, "different destination") {
		t.Fatalf("changed alias: %+v, %v", result, err)
	}
	unbound, err := tool.Execute(t.Context(), map[string]any{"host": "BUILD", "command": "pwd"})
	if err != nil || unbound.Success || !strings.Contains(unbound.Error, "bound to the saved workspace") {
		t.Fatalf("unbound call to saved alias: %+v, %v", unbound, err)
	}
	runCommand(resumed, "/ssh-workspace clear")
	cleared, _, err := resumed.sessionManager.LoadSession(id)
	if err != nil || cleared.SSHWorkspace != nil || resumed.SSHWorkspace() != (ssh.Workspace{}) {
		t.Fatalf("clear did not persist, session load error: %v", err)
	}
	result, err = tool.Execute(t.Context(), args)
	if err != nil || result.Success || !strings.Contains(result.Error, "unavailable") {
		t.Fatalf("cleared binding: %+v, %v", result, err)
	}
}
