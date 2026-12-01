package app

import (
	"encoding/json"
	"testing"

	"gokin/internal/agent"
	"gokin/internal/chat"
	"gokin/internal/tasks"
)

func TestSDKTaskOutputSessionAndConnectionOwnership(t *testing.T) {
	first := &App{session: chat.NewSession()}
	other := &App{session: chat.NewSession()}
	stream, otherStream := NewHeadlessStreamState(), NewHeadlessStreamState()
	ctx := ContextWithSDKBackgroundTasks(t.Context(), stream)
	const taskID = "task_1_17_1"
	const secret = "first session output"
	finish := stream.background.start(first.session.GetID(), agent.BackgroundTask{
		ID: taskID, TaskType: "local_bash",
		ReadOutput: func() tasks.SDKOutputTail { return tasks.SDKOutputTail{Output: secret, TotalBytes: int64(len(secret))} },
	}, func(map[string]any) {}, nil, nil)
	check := func(a *App, s *HeadlessStreamState, want string) {
		t.Helper()
		ctx := ContextWithSDKBackgroundTasks(ctx, s)
		raw := json.RawMessage(`{"subtype":"get_task_output","task_id":"` + taskID + `"}`)
		got, err := a.HandleSDKControl(ctx, raw)
		if err != nil || got["output"] != want {
			t.Fatalf("output = %v, %v, want %q", got, err, want)
		}
	}
	check(first, stream, secret)
	check(other, stream, "")
	check(first, otherStream, "")
	finish(&agent.AgentResult{Status: agent.AgentStatusCompleted})
	check(first, stream, secret)
	check(other, stream, "")
	check(first, otherStream, "")
}
