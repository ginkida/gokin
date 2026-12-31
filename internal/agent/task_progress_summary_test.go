package agent

import (
	"strings"
	"testing"

	"gokin/internal/client"
	"gokin/internal/testkit"
	"gokin/internal/tools"

	"google.golang.org/genai"
)

type taskSummaryTestClient struct {
	*testkit.MockClient
	aux *taskSummaryTestClient
}

func (c *taskSummaryTestClient) GetProvider() string { return "glm" }

func (c *taskSummaryTestClient) CloneForAuxiliaryClient() (client.Client, bool) {
	return c.aux, true
}

func (c *taskSummaryTestClient) WithModel(model string) client.Client {
	c.SetModel(model)
	return c
}

func TestTaskProgressSummaryUsesIsolatedAuxiliaryModel(t *testing.T) {
	for _, key := range []string{"GOKIN_SMALL_FAST_MODEL", "ANTHROPIC_DEFAULT_HAIKU_MODEL", "ANTHROPIC_SMALL_FAST_MODEL"} {
		t.Setenv(key, "")
	}
	base := &taskSummaryTestClient{MockClient: testkit.NewMockClient()}
	base.SetModel("glm-5")
	base.SetSystemInstruction("foreground instructions")
	base.aux = &taskSummaryTestClient{MockClient: testkit.NewMockClient().EnqueueText("Reviewed files.\nChecking tests.")}
	base.aux.SetModel("glm-5")
	records := 0
	ctx := client.ContextWithAuxiliaryRequests(t.Context(), client.AuxiliaryRequestPolicy{
		Record: func(string, string, *client.Response) { records++ },
	})
	const secret = "ghp_abcdefghijklmnopqrstuvwxyz1234567890"
	a := &Agent{client: base, runCtx: ctx, history: []*genai.Content{
		{Role: genai.RoleModel, Parts: []*genai.Part{
			{Thought: true, Text: "private reasoning"},
			{Text: "Read source files " + secret},
		}},
	}}
	got := a.summarizeTaskProgress(t.Context(), "Review source", TaskProgress{ToolUses: 1, LastTool: "read"})
	if got != "Reviewed files. Checking tests." || records != 1 {
		t.Fatalf("summary = %q, auxiliary usage records = %d", got, records)
	}
	calls := base.aux.Calls()
	if len(calls) != 1 || !strings.Contains(calls[0].Message, "Read source files") ||
		strings.Contains(calls[0].Message, secret) || strings.Contains(calls[0].Message, "private reasoning") ||
		len(base.Calls()) != 0 || base.SystemInstruction() != "foreground instructions" {
		t.Fatalf("incorrect summary request or foreground client mutation: %+v", calls)
	}
}

func TestTaskProgressSummaryChargesBudgetButNotTurns(t *testing.T) {
	for _, key := range []string{"GOKIN_SMALL_FAST_MODEL", "ANTHROPIC_DEFAULT_HAIKU_MODEL", "ANTHROPIC_SMALL_FAST_MODEL"} {
		t.Setenv(key, "")
	}
	base := &taskSummaryTestClient{MockClient: testkit.NewMockClient().EnqueueText("final answer")}
	base.aux = &taskSummaryTestClient{MockClient: testkit.NewMockClient().EnqueueText("Checking tests.")}
	base.SetModel("glm-5")
	base.aux.SetModel("glm-5")
	metered := newInvocationBudgetClientWithCalculator(base, fixedInvocationCost(0.25))
	ctx := tools.ContextWithMaxBudgetUSD(tools.ContextWithMaxTurns(t.Context(), 1), 1)
	a := &Agent{client: metered, runCtx: ctx}
	if got := a.summarizeTaskProgress(t.Context(), "Review source", TaskProgress{ToolUses: 1, LastTool: "read"}); got != "Checking tests." {
		t.Fatalf("summary = %q", got)
	}
	if used, _ := tools.InvocationModelTurnsClaimed(ctx); used != 0 {
		t.Fatalf("summary used %d model turns", used)
	}
	ledger, _ := tools.InvocationBudgetLedgerFromContext(ctx)
	if _, spent := ledger.Snapshot(); spent != 0.25 {
		t.Fatalf("summary spend = %v, want 0.25", spent)
	}
	stream, err := metered.SendMessage(ctx, "last allowed round")
	if err != nil {
		t.Fatal("summary took the caller's last round:", err)
	}
	if _, err := stream.CollectContext(ctx); err != nil {
		t.Fatal(err)
	}
}
