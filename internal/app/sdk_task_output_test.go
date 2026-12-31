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

func TestSDKTaskOutputReconnectReadsOnlySelectedSession(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	session := chat.NewSession()
	manager, err := chat.NewSessionManager(session, chat.DefaultSessionManagerConfig())
	if err != nil {
		t.Fatal(err)
	}
	original := &App{session: session, sessionManager: manager}
	t.Cleanup(func() { _ = original.ReleaseSessionWriterLease() })
	const id = "task_2_17_1"
	want := tasks.SDKOutputTail{Output: "finished\n[exited with code 0]\n", TotalBytes: 9000, Truncated: true}
	stream := NewHeadlessStreamState()
	finish := stream.background.start(session.GetID(), agent.BackgroundTask{
		ID: id, TaskType: "local_bash", ReadOutput: func() tasks.SDKOutputTail { return want },
	}, func(map[string]any) {}, nil, original.saveSDKShellOutput)
	finish(&agent.AgentResult{Status: agent.AgentStatusCompleted})
	if err := original.ReleaseSessionWriterLease(); err != nil {
		t.Fatal(err)
	}

	resumed := chat.NewSession()
	resumed.SetID(session.GetID())
	resumedManager, err := chat.NewSessionManager(resumed, chat.DefaultSessionManagerConfig())
	if err != nil {
		t.Fatal(err)
	}
	reconnected := &App{session: resumed, sessionManager: resumedManager}
	ctx := ContextWithSDKBackgroundTasks(t.Context(), NewHeadlessStreamState())
	req := json.RawMessage(`{"subtype":"get_task_output","task_id":"` + id + `"}`)
	got, err := reconnected.HandleSDKControl(ctx, req)
	if err != nil || got["output"] != want.Output || got["total_bytes"] != want.TotalBytes || got["truncated"] != want.Truncated {
		t.Fatalf("reconnected output = %v, %v", got, err)
	}
	resumed.SetID(chat.NewSession().GetID())
	got, err = reconnected.HandleSDKControl(ctx, req)
	if err != nil || got["output"] != "" || got["total_bytes"] != int64(0) || got["truncated"] != false {
		t.Fatalf("other session output = %v, %v", got, err)
	}
}
