package permission

import (
	"context"
	"sync/atomic"
	"testing"
)

func TestRequiredToolAskBeatsAllowsBypassAndSessionCache(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		rules := DefaultRules()
		rules.SetPolicy("probe", LevelAllow)
		manager := NewManager(rules, enabled)
		manager.SetRunToolRules([]string{"probe"}, nil)
		calls := 0
		manager.SetPromptHandler(func(context.Context, *Request) (Decision, error) { calls++; return DecisionAllowSession, nil })
		args := map[string]any{"value": "same"}
		ctx := ContextWithToolRequirement(t.Context(), "probe", args, &ToolRequirement{Decision: "ask"})
		ctx = ContextWithHookDecision(ctx, "probe", args, "allow")
		for range 2 {
			result, err := manager.CheckWithTemporaryToolRules(ctx, "probe", args, []string{"probe"}, nil)
			if err != nil || !result.Allowed {
				t.Fatal(enabled, result, err)
			}
		}
		if calls != 2 {
			t.Fatal("required ask reused approval", enabled, calls)
		}
		manager.SetDontAsk(true)
		result, err := manager.Check(ctx, "probe", args)
		if err != nil || result.Allowed || calls != 2 {
			t.Fatal("dontAsk approved required UI", result, err, calls)
		}
	}
}

func TestRequiredToolDenialAndRevocation(t *testing.T) {
	args := map[string]any{"value": "original"}
	manager := NewManager(DefaultRules(), false)
	called := false
	manager.SetPromptHandler(func(context.Context, *Request) (Decision, error) { called = true; return DecisionAllow, nil })
	ctx := ContextWithToolRequirement(t.Context(), "probe", args, &ToolRequirement{Decision: "deny"})
	result, err := manager.Check(ctx, "probe", args)
	if err != nil || result.Allowed || called {
		t.Fatal(result, err, called)
	}
	var current atomic.Bool
	current.Store(true)
	ctx = ContextWithToolRequirement(t.Context(), "probe", args, &ToolRequirement{Decision: "ask", Current: current.Load})
	manager.SetPromptHandler(func(context.Context, *Request) (Decision, error) { current.Store(false); return DecisionAllow, nil })
	result, err = manager.Check(ctx, "probe", args)
	if err == nil || result.Allowed {
		t.Fatal("approval survived server policy change", result, err)
	}
	if _, err := BindToolRequirementApproval(ctx, "probe", args); err == nil {
		t.Fatal("stale approval bound to execution")
	}
}

func TestRequiredToolChangedInputCannotDropRestriction(t *testing.T) {
	manager := NewManager(DefaultRules(), false)
	ctx := ContextWithToolRequirement(t.Context(), "probe", map[string]any{"value": "first"}, &ToolRequirement{Decision: "ask"})
	result, err := manager.Check(ctx, "probe", map[string]any{"value": "changed"})
	if err != nil || result.Allowed {
		t.Fatal("changed arguments escaped server restriction", result, err)
	}
	if _, err := BindToolRequirementApproval(ctx, "probe", map[string]any{"value": "changed"}); err == nil {
		t.Fatal("changed input bound an approval")
	}
}
