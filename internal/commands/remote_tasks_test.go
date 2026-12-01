package commands

import (
	"context"
	"strings"
	"testing"

	"gokin/internal/tools"
)

type commandRemoteTasks struct {
	info    tools.RemoteTaskInfo
	cancels int
	inputs  []string
}

func (r *commandRemoteTasks) ListRemoteTasks() []tools.RemoteTaskInfo {
	summary := r.info
	summary.Output = ""
	return []tools.RemoteTaskInfo{summary}
}
func (r *commandRemoteTasks) RemoteTask(id string) (tools.RemoteTaskInfo, bool) {
	return r.info, r.info.ID == id
}
func (r *commandRemoteTasks) WaitRemoteTask(context.Context, string) (tools.RemoteTaskInfo, error) {
	return r.info, nil
}
func (r *commandRemoteTasks) CancelRemoteTask(context.Context, string) error {
	r.cancels++
	r.info.CancelRequested = true
	return nil
}

func (r *commandRemoteTasks) ResumeRemoteTaskInput(_ context.Context, id string) error {
	r.inputs = append(r.inputs, id)
	return nil
}

type remoteTasksApp struct {
	*fakeAppForTasks
	remote tools.RemoteTaskRunner
}

func (a *remoteTasksApp) GetRemoteTaskRunner() tools.RemoteTaskRunner { return a.remote }

func TestTasksCommandRemoteOnlyListDetailAndCooperativeStop(t *testing.T) {
	runner := &commandRemoteTasks{info: tools.RemoteTaskInfo{ID: "mcp_full-task-id", Server: "service", Tool: "deploy", Status: "working", Output: "retained remote progress"}}
	app := &remoteTasksApp{fakeAppForTasks: newTasksApp(nil), remote: runner}
	command := &TasksCommand{}
	list, err := command.Execute(t.Context(), nil, app)
	if err != nil || !strings.Contains(list, runner.info.ID) || strings.Contains(list, "No background tasks") {
		t.Fatalf("list: %s %v", list, err)
	}
	detail, err := command.Execute(t.Context(), []string{"mcp_full"}, app)
	if err != nil || !strings.Contains(detail, runner.info.Output) {
		t.Fatalf("detail: %s %v", detail, err)
	}
	stopped, err := command.Execute(t.Context(), []string{"stop", runner.info.ID}, app)
	if err != nil || runner.cancels != 1 || !strings.Contains(stopped, "Completed: false") || !strings.Contains(stopped, "Cancellation requested") {
		t.Fatalf("stop: %s %v", stopped, err)
	}
	if _, err := command.Execute(t.Context(), []string{"stop", "mcp_missing"}, app); err == nil {
		t.Fatal("unknown task accepted")
	}
}

func TestTasksCommandInputResolvesOwnedTaskAndDoesNotCancelIt(t *testing.T) {
	runner := &commandRemoteTasks{info: tools.RemoteTaskInfo{ID: "mcp_task-with-input", Server: "service", Tool: "slow", Status: "input_required", InputRecovery: true}}
	app := &remoteTasksApp{fakeAppForTasks: newTasksApp(nil), remote: runner}
	command := &TasksCommand{}
	result, err := command.Execute(t.Context(), []string{"input", "mcp_task"}, app)
	if err != nil || len(runner.inputs) != 1 || runner.inputs[0] != runner.info.ID || runner.cancels != 0 || !strings.Contains(result, runner.info.ID) {
		t.Fatalf("input control routed incorrectly: %s %v", result, err)
	}
	for _, args := range [][]string{{"input"}, {"input", "agent-id"}, {"input", "mcp_unknown"}} {
		_, _ = command.Execute(t.Context(), args, app)
		if len(runner.inputs) != 1 {
			t.Fatal("invalid request reached input controller")
		}
	}
}
