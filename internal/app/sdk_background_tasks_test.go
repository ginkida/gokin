package app

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	"gokin/internal/agent"
)

func TestSDKBackgroundTaskControlsStayWithinConnection(t *testing.T) {
	var first, second HeadlessStreamState
	var stops [2]int
	var subtypes []string
	emit := func(frame map[string]any) { subtypes = append(subtypes, frame["subtype"].(string)) }
	task := agent.BackgroundTask{ID: "same-task", Description: "test", Cancel: func() { stops[0]++ }}
	finish := first.background.start("", task, emit, nil, nil)
	task.Cancel = func() { stops[1]++ }
	finishSecond := second.background.start("", task, func(map[string]any) {}, nil, nil)

	ctx := ContextWithSDKBackgroundTasks(t.Context(), &first)
	for _, id := range []json.RawMessage{json.RawMessage(`"missing"`), json.RawMessage(`"same-task"`)} {
		if _, err := stopSDKBackgroundTask(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	finish(&agent.AgentResult{Status: agent.AgentStatusCancelled})
	if _, err := stopSDKBackgroundTask(ctx, json.RawMessage(`"same-task"`)); err != nil {
		t.Fatal(err)
	}
	if stops != [2]int{1, 0} {
		t.Fatalf("stop calls = %v, want 1 for first connection and 0 for second", stops)
	}
	if want := []string{"task_started", "background_tasks_changed", "task_updated", "task_notification", "background_tasks_changed"}; !slices.Equal(subtypes, want) {
		t.Fatalf("frames = %v, want %v", subtypes, want)
	}
	finishSecond(&agent.AgentResult{Status: agent.AgentStatusCompleted})
}

func TestSDKBackgroundRunningTaskControl(t *testing.T) {
	t.Setenv("CLAUDE_CODE_DISABLE_BACKGROUND_TASKS", "0")
	var first, second HeadlessStreamState
	var moves int
	task := agent.BackgroundTask{
		ID: "foreground", ToolUseID: "tool", Cancel: func() {},
		Promote: func() bool { moves++; return true },
	}
	finish := first.background.start("", task, func(map[string]any) {}, nil, nil)
	defer finish(&agent.AgentResult{Status: agent.AgentStatusCompleted})
	firstCtx := ContextWithSDKBackgroundTasks(t.Context(), &first)
	secondCtx := ContextWithSDKBackgroundTasks(t.Context(), &second)
	id := json.RawMessage(`"tool"`)
	for _, tc := range []struct {
		name string
		ctx  context.Context
		id   json.RawMessage
		want bool
	}{
		{"other connection", secondCtx, id, false},
		{"omitted and empty", secondCtx, nil, true},
		{"matching", firstCtx, id, true},
		{"already promoted", firstCtx, id, false},
	} {
		out, err := backgroundSDKTasks(tc.ctx, tc.id)
		if err != nil || out["backgrounded"] != tc.want {
			t.Errorf("%s: response = %v, %v; want backgrounded=%v", tc.name, out, err, tc.want)
		}
	}
	t.Setenv("CLAUDE_CODE_DISABLE_BACKGROUND_TASKS", "1")
	if _, err := backgroundSDKTasks(firstCtx, nil); err == nil {
		t.Error("background control succeeded while disabled")
	}
	if moves != 1 {
		t.Fatalf("transfers = %d, want 1", moves)
	}
}
