package permission

import (
	"context"
	"testing"
)

func TestSDKPlanFileReviewRequiresFreshHostApproval(t *testing.T) {
	m := NewManager(NewRulesFromConfig("allow", nil), true)
	m.SetSDKMode("plan")
	args := map[string]any{"file_path": "fixture.txt", "content": "example"}
	ctx := ContextWithWorkDir(t.Context(), t.TempDir())
	decision := DecisionAllow
	var asks int
	ctx = ContextWithPromptHandler(ctx, func(_ context.Context, req *Request) (Decision, error) {
		if !req.PlanFileReview {
			t.Fatal("approval lost the plan-mode reason")
		}
		asks++
		return decision, nil
	})
	if response, err := m.Check(ctx, "write", args); err != nil || response.Allowed || asks != 0 {
		t.Fatalf("a non-SDK host received plan authority: %+v (%v), asks=%d", response, err, asks)
	}
	ctx = ContextWithLocalSDKPlanMode(ctx)
	approved, err := m.Check(ctx, "write", args)
	if err != nil || !approved.Allowed || !approved.ApprovalCurrent(ctx) || asks != 1 {
		t.Fatalf("one-shot plan approval failed: %+v (%v), asks=%d", approved, err, asks)
	}
	decision = DecisionAllowSession
	if response, err := m.Check(ctx, "write", args); err != nil || response.Allowed || asks != 2 {
		t.Fatalf("a repeated request reused or saved an approval: %+v (%v), asks=%d", response, err, asks)
	}
	m.SetSDKToolRules(RunToolRules{Deny: []string{"write"}})
	if approved.ApprovalCurrent(ctx) {
		t.Fatal("plan approval survived the permission policy change")
	}
	if response, err := m.Check(ctx, "write", args); err != nil || response.Allowed || asks != 2 {
		t.Fatalf("an explicit deny reached the callback: %+v (%v), asks=%d", response, err, asks)
	}
}
