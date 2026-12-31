package tools

import (
	"errors"
	"strings"
	"testing"
	"time"

	"gokin/internal/client"

	"google.golang.org/genai"
)

// Only an explicit capability ceiling ends a headless run at once. A name the
// request merely did not advertise is an error the model can recover from.
func TestHeadlessRunSurvivesToolMissingFromSchema(t *testing.T) {
	for _, tc := range []struct {
		name, call, message string
		ceiling             []string
		strict              bool
		edits, requests     int
		denials             int
		stop                error
	}{
		{name: "unknown", call: "web_browser", message: "unknown tool: web_browser", edits: 2, requests: 4},
		{name: "unknown strict", call: "web_browser", message: "unknown tool: web_browser", strict: true, edits: 2, requests: 4},
		{name: "disabled", call: "hidden", message: "not available in this request", edits: 2, requests: 4, denials: 1},
		{name: "disabled strict", call: "hidden", strict: true, edits: 1, requests: 2, denials: 1, stop: ErrStrictPermissionDenied},
		{name: "ceiling", call: "web_browser", ceiling: []string{"edit"}, edits: 1, requests: 2, stop: errToolCeiling},
	} {
		t.Run(tc.name, func(t *testing.T) {
			registry := NewRegistry()
			edit, hidden := &scriptedStaticTool{name: "edit", content: "ok"}, &scriptedStaticTool{name: "hidden", content: "ok"}
			registry.MustRegister(edit)
			registry.MustRegister(hidden)
			call := func(id, name string) *client.StreamingResponse {
				return buildExecutorTestStream(client.ResponseChunk{
					FunctionCalls: []*genai.FunctionCall{{ID: id, Name: name, Args: map[string]any{"file_path": id}}},
					Done:          true, FinishReason: genai.FinishReasonStop,
				})
			}
			model := &scriptedExecutorClient{model: "glm-5.3", responses: []*client.StreamingResponse{
				call("first", "edit"), call("miss", tc.call), call("second", "edit"), buildExecutorTestTextStream("both edits done"),
			}}
			executor := NewExecutor(registry, model, time.Second)
			executor.preFlightChecks = false
			ctx, state := ContextWithHeadlessPermissions(t.Context(), tc.strict, "bypassPermissions")
			ctx = ContextWithToolSchemaCeiling(ctx, executor, []string{"edit"})
			if tc.ceiling != nil {
				ctx = ContextWithToolCapabilityCeiling(ctx, tc.ceiling)
			}
			history, text, err := executor.Execute(ctx, nil, "make both edits")
			if edit.calls != tc.edits || hidden.calls != 0 || model.next != tc.requests || len(state.Denials()) != tc.denials ||
				!errors.Is(PermissionStopError(ctx), tc.stop) {
				t.Fatalf("edits=%d hidden=%d requests=%d denials=%v stop=%v", edit.calls, hidden.calls, model.next, state.Denials(), PermissionStopError(ctx))
			}
			if tc.stop == nil && (err != nil || text != "both edits done") {
				t.Fatalf("text=%q err=%v", text, err)
			}
			var got string
			for _, content := range history {
				for _, part := range content.Parts {
					if r := part.FunctionResponse; r != nil && r.ID == "miss" {
						got, _ = r.Response["error"].(string)
					}
				}
			}
			if !strings.Contains(got, tc.message) || strings.Contains(got, "Did you mean: hidden") {
				t.Fatalf("model saw %q", got)
			}
		})
	}
}
