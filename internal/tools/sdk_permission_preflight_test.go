package tools

import (
	"context"
	"testing"

	"gokin/internal/permission"
)

func TestSDKPromptPreflightPublishesAskWithoutPrompting(t *testing.T) {
	for _, mode := range []string{"ask", "deny", "no manager"} {
		t.Run(mode, func(t *testing.T) {
			registry := NewRegistry()
			tool := &scriptedStaticTool{name: "write", content: "must not execute"}
			registry.MustRegister(tool)
			var manager *permission.Manager
			if mode != "no manager" {
				rules := permission.DefaultRules()
				policy := permission.LevelAsk
				if mode == "deny" {
					policy = permission.LevelDeny
				}
				rules.SetPolicy("write", policy)
				manager = permission.NewManager(rules, true)
			}
			ctx, _ := ContextWithHeadlessPermissions(t.Context(), false, "default")
			prompts := 0
			ctx = permission.ContextWithPromptHandler(ctx, func(context.Context, *permission.Request) (permission.Decision, error) {
				prompts++
				return permission.DecisionAllow, nil
			})
			ctx = ContextWithHeadlessToolPolicy(ctx, registry, manager, nil)
			advertised := FilterHeadlessTools(ctx, registry.GeminiTools())
			got := len(advertised) > 0 && len(advertised[0].FunctionDeclarations) > 0
			if got != (mode != "deny") || prompts != 0 {
				t.Fatalf("advertised=%v prompts=%d", got, prompts)
			}
			allowed := PreflightToolPermission(ctx, manager, registry, nil, tool, map[string]any{"file_path": "file"}, t.TempDir())
			if allowed != (mode != "deny") || prompts != 0 {
				t.Fatalf("preflight allowed=%v prompts=%d", allowed, prompts)
			}
		})
	}
}
