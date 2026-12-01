package app

import (
	"encoding/json"
	"strings"
	"testing"

	"gokin/internal/agent"
)

func TestSDKAgentLaunchRejectsLateChangesAndAcceptsIdenticalReplay(t *testing.T) {
	application := &App{agentTypeRegistry: agent.NewAgentTypeRegistry()}
	first := json.RawMessage(`{"subtype":"initialize","agents":{"reviewer":{"description":"Review work","prompt":"First prompt","tools":[]}}}`)
	changed := json.RawMessage(`{"subtype":"initialize","agents":{"reviewer":{"description":"Review work","prompt":"Changed prompt","tools":["Write"]}}}`)
	if _, err := application.HandleSDKControl(t.Context(), first); err == nil || !strings.Contains(err.Error(), "before the first prompt") {
		t.Fatalf("late initial definition err=%v", err)
	}
	launch := ContextWithSDKAgentLaunch(t.Context())
	if _, err := application.HandleSDKControl(launch, first); err != nil {
		t.Fatalf("valid launch: %v", err)
	}
	if _, err := application.HandleSDKControl(t.Context(), first); err != nil {
		t.Fatalf("identical replay: %v", err)
	}
	if _, err := application.HandleSDKControl(launch, changed); err == nil || !strings.Contains(err.Error(), "already fixed") {
		t.Fatalf("changed launch definitions accepted: %v", err)
	}
	definition, ok := application.agentTypeRegistry.GetDynamic("reviewer")
	if !ok || len(definition.AllowedTools) != 0 || !definition.ToolsSpecified || definition.SystemPrompt != "First prompt" {
		t.Fatalf("changed frame replaced published definition: %+v", definition)
	}
}

func TestSDKAgentLaunchWaitsForSuccessfulInitialize(t *testing.T) {
	application := &App{agentTypeRegistry: agent.NewAgentTypeRegistry()}
	launch := ContextWithSDKAgentLaunch(t.Context())
	wire := json.RawMessage(`{"subtype":"initialize","title":123,"agents":{"reviewer":{"description":"Review work","prompt":""}}}`)
	if _, err := application.HandleSDKControl(launch, wire); err == nil {
		t.Fatal("invalid initialize succeeded")
	}
	if application.agentTypeRegistry.Exists("reviewer") {
		t.Fatal("agent was published despite later initialize failure")
	}
}
