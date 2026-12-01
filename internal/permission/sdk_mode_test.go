package permission

import (
	"context"
	"testing"
)

func TestSDKPermissionModeKeepsNativeDenialsAndExplicitAsk(t *testing.T) {
	rules := NewRulesFromConfig("ask", map[string]string{"write": "deny", "bash": "ask", "edit": "ask"})
	m := NewManager(rules, true)
	m.SetRunToolRules(nil, []string{"mkdir"})
	prompts := 0
	m.SetPromptHandler(func(context.Context, *Request) (Decision, error) {
		prompts++
		return DecisionAllow, nil
	})
	check := func(tool string, allowed bool) {
		t.Helper()
		result, err := m.Check(t.Context(), tool, nil)
		if err != nil || result.Allowed != allowed {
			t.Fatalf("tool %s: got %v, %v, want allowed %v", tool, result, err, allowed)
		}
	}
	m.SetSDKMode("acceptEdits")
	check("write", false)
	check("mkdir", false)
	check("edit", true)
	if prompts != 0 {
		t.Fatal("acceptEdits prompted for the allowed edit")
	}
	m.SetSDKMode("bypassPermissions")
	check("write", false)
	check("mkdir", false)
	check("bash", true)
	check("unlisted_tool", true)
	if prompts != 1 {
		t.Fatal("bypass failed to preserve the explicit ask", prompts)
	}
	m.SetSDKMode("default")
	check("edit", true)
	if prompts != 2 {
		t.Fatal("edit grant survived the transition back to default", prompts)
	}
}
