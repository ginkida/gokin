package agent

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"sync"
	"testing"

	"google.golang.org/genai"

	"gokin/internal/testkit"
	"gokin/internal/tools"
)

// Shaped like an AWS key ID, assembled so that no scanner mistakes this file.
var syntheticSecret = "AK" + "IA" + strings.Repeat("Q7", 8)

type cannedTool struct {
	name   string
	result tools.ToolResult
}

func (c cannedTool) Name() string        { return c.name }
func (c cannedTool) Description() string { return c.name }
func (c cannedTool) Declaration() *genai.FunctionDeclaration {
	return &genai.FunctionDeclaration{Name: c.name}
}
func (c cannedTool) Validate(map[string]any) error { return nil }
func (c cannedTool) Execute(context.Context, map[string]any) (tools.ToolResult, error) {
	return c.result, nil
}

type typedData struct {
	Note string `json:"note"`
}

func redactionAgent(t *testing.T, canned ...cannedTool) *Agent {
	t.Helper()
	registry := tools.NewRegistry()
	for _, tool := range canned {
		registry.MustRegister(tool)
	}
	return NewAgent(AgentTypeGeneral, nil, registry, testkit.ResolvedTempDir(t), 5, "", nil, nil)
}

func responseText(t *testing.T, result toolCallResult) string {
	t.Helper()
	data, err := json.Marshal(result.Response.Response)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestSubAgentToolResultsAreRedacted(t *testing.T) {
	var mu sync.Mutex
	var summaries []string
	for name, result := range map[string]tools.ToolResult{
		"content":    {Success: true, Content: "key " + syntheticSecret},
		"error":      {Error: "failed with " + syntheticSecret, Content: "output " + syntheticSecret},
		"map data":   {Success: true, Content: "ok", Data: map[string]any{"value": syntheticSecret}},
		"typed data": {Success: true, Content: "ok", Data: typedData{Note: syntheticSecret}},
	} {
		t.Run(name, func(t *testing.T) {
			a := redactionAgent(t, cannedTool{"canned", result})
			a.SetOnToolActivity(func(_, _ string, _ map[string]any, status string, _ bool, summary string) {
				mu.Lock()
				defer mu.Unlock()
				summaries = append(summaries, summary)
			})
			call := &genai.FunctionCall{ID: "1", Name: "canned"}
			if text := responseText(t, a.executeToolSafely(t.Context(), call)); strings.Contains(text, syntheticSecret) || !strings.Contains(text, "[REDACTED]") {
				t.Errorf("sent to the model: %s", text)
			}
			nested, _ := json.Marshal(a.executeNestedToolResultSafely(t.Context(), call))
			if strings.Contains(string(nested), syntheticSecret) {
				t.Errorf("returned to a hook, skill or check: %s", nested)
			}
			planned, _ := json.Marshal(a.executeToolAction(t.Context(), &PlannedAction{ToolName: "canned"}, a.startTime))
			if strings.Contains(string(planned), syntheticSecret) {
				t.Errorf("returned to the planner: %s", planned)
			}
		})
	}
	if text := strings.Join(summaries, "\n"); strings.Contains(text, syntheticSecret) || text == "" {
		t.Errorf("shown as tool activity: %q", text)
	}
}

func TestSubAgentAutoFixResultIsRedacted(t *testing.T) {
	a := redactionAgent(t,
		cannedTool{"edit", tools.NewErrorResult("old_string not found in file")},
		cannedTool{"read", tools.NewSuccessResult("value " + syntheticSecret)})
	args := map[string]any{"file_path": "notes.txt", "old_string": "a", "new_string": "b"}
	raw := tools.ToolResult{Content: "old_string not found in file", Error: "old_string not found in file"}
	text := responseText(t, a.finishToolWithReflection(t.Context(), &genai.FunctionCall{ID: "1", Name: "edit", Args: args}, raw, 0))
	if !strings.Contains(text, "Auto-recovery") {
		t.Fatalf("the auto-fix path was not taken: %s", text)
	}
	if strings.Contains(text, syntheticSecret) {
		t.Fatalf("sent to the model: %s", text)
	}
}

// Redaction may rewrite a path in Data, so the write ledger must not read it.
func TestSubAgentRedactionKeepsExactWrittenPaths(t *testing.T) {
	path := "out/" + syntheticSecret + ".txt"
	result := tools.NewSuccessResultWithData("saved", map[string]any{"written_paths": []string{path}, "workspace_observed": true})
	for name, run := range map[string]func(*Agent, *genai.FunctionCall){
		"tool call": func(a *Agent, call *genai.FunctionCall) { a.executeToolSafely(t.Context(), call) },
		"nested":    func(a *Agent, call *genai.FunctionCall) { a.executeNestedToolResultSafely(t.Context(), call) },
	} {
		a := redactionAgent(t, cannedTool{"memorize", result})
		run(a, &genai.FunctionCall{ID: "1", Name: "memorize"})
		if got := a.GetTouchedPaths(); !reflect.DeepEqual(got, []string{path}) {
			t.Errorf("%s: touched paths = %v", name, got)
		}
	}
}
