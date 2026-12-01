package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"google.golang.org/genai"

	"gokin/internal/client"
	"gokin/internal/hooks"
	"gokin/internal/testkit"
	"gokin/internal/tools"
)

func TestInterruptedAgentRestoresMessageOriginWithinSession(t *testing.T) {
	newAgent := func() *Agent {
		a := NewAgent(AgentTypeGeneral, testkit.NewMockClient(), tools.NewRegistry(), t.TempDir(), 3, "", nil, nil)
		a.ID = "leaf"
		return a
	}
	var event client.MessageEvent
	root := client.ContextWithMessageObserver(context.Background(), func(got client.MessageEvent) { event = got })
	nested := client.ContextWithMessageParent(root, "parent", "launch-parent", "")
	a := newAgent()
	bound := a.withMessageOrigin(nested, hooks.RuntimeInfo{SessionID: "original", ToolUseID: "launch-leaf"})
	var output strings.Builder
	a.retainInterruptedResponse(bound, &client.Response{Text: "Partial", Parts: []*genai.Part{
		{Text: "Partial"},
		{FunctionCall: &genai.FunctionCall{ID: "proposed", Name: "read"}},
	}}, &output)
	if output.String() != "Partial" || event.Kind != "aborted_content" || event.AgentID != "leaf" || event.ParentToolUseID != "launch-leaf" || event.ParentAgentID != "parent" {
		t.Fatalf("interrupted output = %q, event = %+v", output.String(), event)
	}
	data, err := json.Marshal(a.GetState())
	if err != nil {
		t.Fatal(err)
	}
	var state AgentState
	if err := json.Unmarshal(data, &state); err != nil {
		t.Fatal(err)
	}
	restored := newAgent()
	if err := restored.RestoreHistory(&state); err != nil {
		t.Fatal(err)
	}
	if len(restored.history) != 1 || len(restored.history[0].Parts) != 1 || restored.history[0].Parts[0].Text != "Partial" {
		t.Fatalf("restored history = %+v", state.History)
	}
	for _, tt := range []struct {
		session, call, wantCall, wantParent string
	}{
		{"original", "resume-leaf", "launch-leaf", "parent"},
		{"different", "launch-elsewhere", "launch-elsewhere", ""},
	} {
		ctx := restored.withMessageOrigin(root, hooks.RuntimeInfo{SessionID: tt.session, ToolUseID: tt.call})
		client.ObserveToolResult(ctx, "test", json.RawMessage(`{}`))
		if event.Kind != "tool_result_metadata" || event.AgentID != "leaf" || event.ParentToolUseID != tt.wantCall || event.ParentAgentID != tt.wantParent {
			t.Fatalf("session %q emitted %+v", tt.session, event)
		}
	}
}
