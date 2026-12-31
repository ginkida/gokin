package app

import (
	"io"
	"strings"
	"testing"
	"time"

	"gokin/internal/client"
	"gokin/internal/config"
	appcontext "gokin/internal/context"
	"gokin/internal/goals"
	"gokin/internal/testkit"
	"gokin/internal/tools"
	"google.golang.org/genai"
)

type pricedProviderClient struct {
	*testkit.MockClient
	provider string
}

func (c *pricedProviderClient) GetProvider() string { return c.provider }

// newFallbackBillingApp serves the turn from an unpriced subscription provider
// after the priced session provider fails.
func newFallbackBillingApp(t *testing.T) (*App, *testkit.MockClient) {
	t.Helper()
	primary := testkit.NewMockClient().EnqueueStartupError(&client.HTTPError{StatusCode: 503, Message: "service unavailable"})
	primary.SetModel(config.DefaultGLMModel)
	served := testkit.NewMockClient().EnqueueScript(testkit.ResponseScript{Chunks: []client.ResponseChunk{
		{Text: "answered by the fallback"},
		{Done: true, FinishReason: genai.FinishReasonStop, InputTokens: 1_000_000, OutputTokens: 1000},
	}})
	served.SetModel("kimi-for-coding")
	chain, err := client.NewFallbackClient([]client.Client{
		&pricedProviderClient{primary, "glm"}, &pricedProviderClient{served, "kimi"},
	}, []string{"glm", "kimi"})
	if err != nil {
		t.Fatal(err)
	}
	a, _ := newHeadlessPolicyTestApp(t, primary, &appHeadlessScriptedTool{name: "read"})
	a.config.Model.Provider, a.config.Model.Name = "glm", config.DefaultGLMModel
	a.client = chain
	a.executor = tools.NewExecutor(a.registry, chain, time.Second)
	a.executor.SetCostCalculator(appcontext.UsageCost)
	a.executor.SetHandler(a.buildExecutionHandler(nil))
	a.contextManager = appcontext.NewContextManager(t.Context(), a.session, chain, &a.config.Context)
	t.Cleanup(func() { a.contextManager.Close() })
	return a, served
}

func TestUnpricedFallbackIsNotBilledAtTheSessionModelTariff(t *testing.T) {
	a, served := newFallbackBillingApp(t)
	result, err := a.RunHeadlessWithOptions(t.Context(), "answer", HeadlessOptions{
		OutputFormat: HeadlessOutputJSON, Stdout: io.Discard, Stderr: io.Discard, NoSelfReview: true,
	})
	if err != nil || len(served.Calls()) != 1 {
		t.Fatalf("fallback did not serve the turn: calls=%d err=%v", len(served.Calls()), err)
	}
	if result.Usage.InputTokens != 1_000_000 {
		t.Fatalf("fallback tokens were lost: %+v", result.Usage)
	}
	if result.Cost.EstimatedUSD != 0 || result.Cost.Tracked || a.totalEstimatedCost != 0 || !a.costIncomplete {
		t.Fatalf("unpriced response billed as the session model: %+v session=%v incomplete=%v",
			result.Cost, a.totalEstimatedCost, a.costIncomplete)
	}
}

func TestDollarBudgetKeepsTurnOffUnpricedFallback(t *testing.T) {
	a, served := newFallbackBillingApp(t)
	ctx := tools.ContextWithMaxBudgetUSD(t.Context(), 1)
	_, _, err := a.executor.Execute(ctx, nil, "answer")
	if len(served.Calls()) != 0 {
		t.Fatal("a budgeted turn reached a provider without a tariff")
	}
	if err == nil || !strings.Contains(err.Error(), "service unavailable") || !strings.Contains(err.Error(), "kimi/kimi-for-coding") {
		t.Fatalf("error = %v, want the provider failure and the skipped fallback", err)
	}
}

func TestGoalEvaluationIsPartOfPersistedModelUsage(t *testing.T) {
	worker := testkit.NewMockClient().EnqueueText("The complete acceptance condition is verified")
	evaluator := testkit.NewMockClient().EnqueueText(`{"verdict":"met","reason":"The acceptance evidence demonstrates the condition."}`)
	a := newGoalTestApp(t, worker, evaluator)
	result, err := a.RunHeadlessWithOptions(t.Context(), "/goal verify the complete acceptance condition", HeadlessOptions{
		OutputFormat: HeadlessOutputJSON, Stdout: io.Discard, Stderr: io.Discard, MaxTurns: 4,
	})
	if err != nil || result.Goal.Status != goals.Achieved {
		t.Fatalf("goal did not finish: %+v %v", result, err)
	}
	total := 0
	models := a.session.SDKUsage().Models
	for _, row := range models {
		total += row.InputTokens + row.CacheReadInputTokens + row.CacheCreationInputTokens
	}
	if models[evaluator.GetModel()].InputTokens == 0 || total != result.Usage.InputTokens {
		t.Fatalf("persisted usage %+v does not match the invocation's %d input tokens", models, result.Usage.InputTokens)
	}
}

// unpricedFirstChain has the order health scores produce when the selected
// priced provider recently failed more often than its unpriced fallback.
func unpricedFirstChain(t *testing.T, priced *testkit.MockClient) (*client.FallbackClient, *testkit.MockClient) {
	t.Helper()
	priced.SetModel(config.DefaultGLMModel)
	unpriced := testkit.NewMockClient()
	unpriced.SetModel("kimi-for-coding")
	chain, err := client.NewFallbackClient([]client.Client{
		&pricedProviderClient{unpriced, "kimi"}, &pricedProviderClient{priced, "glm"},
	}, []string{"kimi", "glm"})
	if err != nil {
		t.Fatal(err)
	}
	return chain, unpriced
}

func TestDollarBudgetUsesPricedProviderBehindUnpricedOne(t *testing.T) {
	priced := testkit.NewMockClient().EnqueueToolCall("read", map[string]any{"file_path": "notes"}).EnqueueText("answered within budget")
	chain, unpriced := unpricedFirstChain(t, priced)
	a, _ := newHeadlessPolicyTestApp(t, priced, &appHeadlessScriptedTool{name: "read", results: []tools.ToolResult{tools.NewSuccessResult("notes")}})
	a.client = chain
	a.executor.SetClient(chain)
	a.executor.SetCostCalculator(appcontext.UsageCost)
	result, err := a.RunHeadlessWithOptions(t.Context(), "answer", HeadlessOptions{
		OutputFormat: HeadlessOutputJSON, Stdout: io.Discard, Stderr: io.Discard, NoSelfReview: true, MaxBudgetUSD: 1,
	})
	if err != nil || result.Result != "answered within budget" || !result.Cost.Tracked {
		t.Fatalf("a priced provider was available: %+v %v", result, err)
	}
	if len(unpriced.Calls()) != 0 || len(priced.Calls()) != 2 {
		t.Fatalf("unpriced=%d priced=%d requests", len(unpriced.Calls()), len(priced.Calls()))
	}
}

func TestBudgetedGoalEvaluationUsesPricedProviderBehindUnpricedOne(t *testing.T) {
	evaluator := testkit.NewMockClient().EnqueueText(`{"verdict":"met","reason":"The acceptance evidence demonstrates the condition."}`)
	a := newGoalTestApp(t, testkit.NewMockClient(), testkit.NewMockClient())
	chain, unpriced := unpricedFirstChain(t, evaluator)
	a.client = &goalChainClient{Client: a.client, evaluator: chain}
	ctx := tools.ContextWithMaxBudgetUSD(t.Context(), 1)
	verdict, _, _, err := a.evaluateGoal(ctx, &goals.Goal{Condition: "the acceptance condition holds"}, nil)
	if err != nil || verdict.Verdict != "met" {
		t.Fatalf("verdict=%+v err=%v", verdict, err)
	}
	if len(unpriced.Calls()) != 0 || len(evaluator.Calls()) != 1 {
		t.Fatalf("unpriced=%d priced=%d requests", len(unpriced.Calls()), len(evaluator.Calls()))
	}
}

type goalChainClient struct {
	client.Client
	evaluator client.Client
}

func (c *goalChainClient) CloneForAuxiliaryClient() (client.Client, bool) { return c.evaluator, true }
