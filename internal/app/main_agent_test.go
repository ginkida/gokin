package app

import (
	"bytes"
	"io"
	"reflect"
	"strings"
	"testing"

	"gokin/internal/agent"
	"gokin/internal/chat"
	"gokin/internal/testkit"
	"gokin/internal/tools"
)

func TestMainAgentToolCeilingSurvivesProcessCapabilityReconfiguration(t *testing.T) {
	model := testkit.NewMockClient().
		EnqueueToolCall("write", map[string]any{"file_path": "blocked.go"})
	write := &appHeadlessScriptedTool{name: "write", results: []tools.ToolResult{tools.NewSuccessResult("written")}}
	application, _ := newHeadlessPolicyTestApp(t, model, write)
	application.registry.MustRegister(&appHeadlessScriptedTool{name: "read"})
	application.agentTypeRegistry = agent.NewAgentTypeRegistry()
	definitions, err := agent.DecodeClaudeSessionAgents([]byte(`{
		"reviewer": {"description":"Read-only reviewer","prompt":"REVIEW PROMPT","tools":["Read"]}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	application.agentTypeRegistry.SetClaudeSessionAgents(definitions, false)
	application.ConfigureMainAgentSelection(MainAgentOptions{Name: "reviewer"})
	if err := application.ActivateMainAgent(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := application.ConfigureToolCapability(nil, nil); err != nil {
		t.Fatal(err)
	}
	if got := namesFromToolSchema(model.GetTools()); !reflect.DeepEqual(got, []string{"read"}) {
		t.Fatalf("tools %v, want [read]", got)
	}
	var out bytes.Buffer
	result, err := application.RunHeadlessWithOptions(t.Context(), "review only", HeadlessOptions{
		OutputFormat: HeadlessOutputJSON, Stdout: &out, Stderr: io.Discard,
	})
	if err == nil || result.Status != "policy_blocked" || write.CallCount() != 0 {
		t.Fatalf("restricted write: calls=%d result=%+v err=%v", write.CallCount(), result, err)
	}
}

func TestMainAgentRetainsSubagentCeilingWhenProfileChangesOrDisappears(t *testing.T) {
	for _, missing := range []bool{false, true} {
		model := testkit.NewMockClient()
		task := tools.NewTaskTool()
		application, _ := newHeadlessPolicyTestApp(t, model, task)
		application.agentTypeRegistry = agent.NewAgentTypeRegistry()
		if !missing {
			definitions, err := agent.DecodeClaudeSessionAgents([]byte(`{
				"coordinator": {"description":"Coordinator","prompt":"Coordinate","tools":["Agent(general)"]}
			}`))
			if err != nil {
				t.Fatal(err)
			}
			application.agentTypeRegistry.SetClaudeSessionAgents(definitions, false)
		}
		application.session.SetRunPolicy(&chat.SessionRunPolicy{
			MainAgent: "coordinator", ToolCeiling: []string{"task"}, SubagentCeiling: []string{"explore"}, PermissionMode: "default",
		})
		application.ConfigureMainAgentSelection(MainAgentOptions{Name: "coordinator", Resumed: true, FromSession: true})
		if err := application.ActivateMainAgent(t.Context()); err != nil {
			t.Fatal(err)
		}
		got := application.session.RunPolicy().SubagentCeiling
		arg := task.Declaration().Parameters.Properties["subagent_type"]
		if missing {
			if !reflect.DeepEqual(got, []string{"explore"}) || arg == nil || !reflect.DeepEqual(arg.Enum, got) {
				t.Fatalf("missing role got ceiling %v and schema %v", got, arg)
			}
		} else if !reflect.DeepEqual(got, []string{}) || arg != nil {
			t.Fatalf("changed role got ceiling %v and schema %v", got, arg)
		}
	}
}

func TestTaskCeilingRejectsResumingAnUnlistedSavedAgent(t *testing.T) {
	model := testkit.NewMockClient()
	base := tools.NewRegistry()
	runner := agent.NewRunner(t.Context(), model, base, t.TempDir())
	store, err := agent.NewAgentStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runner.SetStore(store)
	if err := store.SaveState(&agent.AgentState{ID: "saved-general", Type: agent.AgentTypeGeneral}); err != nil {
		t.Fatal(err)
	}
	task := tools.NewTaskTool()
	task.SetRunner(&agentRunnerAdapter{runner: runner})
	task.SetAgentTypeCeiling([]string{"explore"})
	for _, background := range []bool{false, true} {
		result, err := task.Execute(t.Context(), map[string]any{
			"prompt": "resume", "resume": "saved-general", "run_in_background": background,
		})
		if err != nil || result.Success || !strings.Contains(result.Error, "outside the task allow-list") {
			t.Fatalf("background=%t, result=%+v err=%v", background, result, err)
		}
	}
}

func TestConfiguredMainAgentRejectsAnUntrustedProjectDefinition(t *testing.T) {
	registry := agent.NewAgentTypeRegistry()
	if err := registry.RegisterDynamicType(&agent.DynamicAgentType{Name: "reviewer", Source: "claude:project"}); err != nil {
		t.Fatal(err)
	}
	application := &App{agentTypeRegistry: registry}
	application.ConfigureMainAgentSelection(MainAgentOptions{Name: "reviewer", FromSettings: true})
	err := application.ActivateMainAgent(t.Context())
	if err == nil || !strings.Contains(err.Error(), "untrusted project") {
		t.Fatalf("configured project agent activated without trust: %v", err)
	}
}

func TestUnavailableConfiguredMainAgentFallsBackWithDiagnostic(t *testing.T) {
	application := &App{agentTypeRegistry: agent.NewAgentTypeRegistry()}
	application.ConfigureMainAgentSelection(MainAgentOptions{Name: "reviewer", FromSettings: true})
	if err := application.ActivateMainAgent(t.Context()); err != nil {
		t.Fatal(err)
	}
	if name := application.activeMainAgentName(); name != "" {
		t.Fatalf("missing profile is active: %q", name)
	}
	if warning := application.takeMainAgentWarning(); !strings.Contains(warning, `Configured main agent "reviewer" is unavailable`) {
		t.Fatalf("warning = %q", warning)
	}
}
