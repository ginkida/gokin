package permission

import (
	"context"
	"testing"
)

func TestWorktreeDiscardRequiresOneShotCurrentHostApproval(t *testing.T) {
	for _, scenario := range []string{"allow", "allow-session", "no-host", "dont-ask", "hard-deny", "changed-input", "changed-policy"} {
		t.Run(scenario, func(t *testing.T) {
			rules := DefaultRules()
			if scenario == "hard-deny" {
				rules.SetPolicy("exit_worktree", LevelDeny)
			}
			manager := NewManager(rules, scenario == "hard-deny")
			input := PromptInput{ToolUseID: "discard-1", ToolName: "exit_worktree", Args: map[string]any{"action": "remove", "discard_changes": true}}
			ctx := ContextWithPromptInput(t.Context(), input)
			if scenario == "dont-ask" {
				manager.SetSDKMode("dontAsk")
			}
			calls := 0
			if scenario != "no-host" {
				ctx = ContextWithPromptHandler(ctx, func(_ context.Context, req *Request) (Decision, error) {
					calls++
					if !req.WorktreeDiscard || req.ToolName != "exit_worktree" || req.RiskLevel != RiskHigh || req.Reason != "discard fixture" {
						t.Errorf("discard prompt = %+v", req)
					}
					switch scenario {
					case "allow-session":
						return DecisionAllowSession, nil
					case "changed-input":
						req.UpdatedInput = map[string]any{"action": "keep"}
					case "changed-policy":
						manager.SetSDKMode("dontAsk")
					}
					return DecisionAllow, nil
				})
			}
			current, err := manager.ConfirmWorktreeDiscard(ctx, "discard fixture")
			if scenario == "allow" {
				if err != nil || current == nil || !current() || calls != 1 {
					t.Fatalf("confirmation did not grant a current one-shot approval: calls %d, error %v", calls, err)
				}
				manager.SetSDKMode("dontAsk")
				if current() {
					t.Fatal("approval survived a permission change")
				}
				return
			}
			if err == nil || current != nil {
				t.Fatal("invalid host decision granted approval")
			}
			if (scenario == "no-host" || scenario == "dont-ask" || scenario == "hard-deny") && calls != 0 {
				t.Fatal("requested approval in an unavailable mode")
			}
		})
	}
}
