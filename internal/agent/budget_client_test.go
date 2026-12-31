package agent

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gokin/internal/client"
	contextmgr "gokin/internal/context"
	"gokin/internal/testkit"
	"gokin/internal/tools"

	"google.golang.org/genai"
)

func fixedInvocationCost(cost float64) invocationCostCalculator {
	return func(string, string, int, int, int) (float64, bool) {
		return cost, true
	}
}

func TestInvocationBudgetClientSharesTurnCapAcrossMethodsAndAuxiliaryClone(t *testing.T) {
	base := &auxiliaryCloneProbeClient{MockClient: testkit.NewMockClient().EnqueueText("first")}
	metered := newInvocationBudgetClient(base)
	ctx := tools.ContextWithMaxTurns(t.Context(), 1)
	stream, err := metered.SendMessage(ctx, "first round")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stream.CollectContext(ctx); err != nil {
		t.Fatal(err)
	}
	clone, ok := client.CloneForAuxiliary(metered)
	if !ok {
		t.Fatal("auxiliary clone missing")
	}
	if _, err := clone.SendMessageWithHistory(ctx, nil, "must not send"); !errors.Is(err, tools.ErrMaxTurnsExceeded) {
		t.Fatal("clone obtained a new turn allowance", err)
	}
	if _, err := metered.SendFunctionResponse(ctx, nil, nil); !errors.Is(err, tools.ErrMaxTurnsExceeded) {
		t.Fatal("function response bypassed the turn cap", err)
	}
	if len(base.Calls()) != 1 || len(base.lastClone.Calls()) != 0 {
		t.Fatal("provider was called after the shared cap")
	}
}

func TestInvocationBudgetClientDoesNotChargeAnExecutorOwnedRoundTwice(t *testing.T) {
	base := testkit.NewMockClient().EnqueueText("verified")
	base.SetModel("glm-5.2")
	metered := newInvocationBudgetClient(base)
	executor := tools.NewExecutor(tools.NewRegistry(), metered, time.Second)
	executor.SetCostCalculator(func(string, string, int, int, int) (float64, bool) { return 0, true })
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	ctx = tools.ContextWithMaxTurns(ctx, 1)
	ctx = tools.ContextWithMaxBudgetUSD(ctx, 1)
	_, _, err := executor.Execute(ctx, nil, "verify")
	if err != nil || len(base.Calls()) != 1 {
		t.Fatal("executor and wrapper claimed the same round twice", err)
	}
	if used, _ := tools.InvocationModelTurnsClaimed(ctx); used != 1 {
		t.Fatal("wrong shared round count", used)
	}
	ledger, _ := tools.InvocationBudgetLedgerFromContext(ctx)
	if _, spent := ledger.Snapshot(); spent != 0 {
		t.Fatal("wrapper repriced the executor-owned request", spent)
	}
}

func TestInvocationBudgetClientExactBudgetRejectsPendingTools(t *testing.T) {
	base := testkit.NewMockClient()
	base.SetModel("glm-5.2")
	base.EnqueueScript(testkit.ResponseScript{Chunks: []client.ResponseChunk{
		{FunctionCalls: []*genai.FunctionCall{{
			ID: "write-1", Name: "write", Args: map[string]any{"path": "x"},
		}}},
		{Done: true, InputTokens: 10, OutputTokens: 5},
	}})
	metered := newInvocationBudgetClientWithCalculator(base, fixedInvocationCost(1))
	ctx := tools.ContextWithMaxBudgetUSD(context.Background(), 1)

	stream, err := metered.SendMessage(ctx, "change a file")
	if err != nil {
		t.Fatalf("SendMessage() startup error = %v", err)
	}
	resp, err := stream.Collect()
	if !errors.Is(err, tools.ErrBudgetExceeded) {
		t.Fatalf("Collect() error = %v, want ErrBudgetExceeded", err)
	}
	if resp == nil || len(resp.FunctionCalls) != 1 || resp.FunctionCalls[0].ID != "write-1" {
		t.Fatalf("partial response lost pending tool call: %+v", resp)
	}
	ledger, _ := tools.InvocationBudgetLedgerFromContext(ctx)
	limit, spent := ledger.Snapshot()
	if limit != 1 || spent != 1 {
		t.Fatalf("ledger = limit %v spent %v, want 1/1", limit, spent)
	}
}

func TestInvocationBudgetClientAllowsFinalTextAtExactBudget(t *testing.T) {
	base := testkit.NewMockClient()
	base.SetModel("glm-5.2")
	base.EnqueueText("complete")
	metered := newInvocationBudgetClientWithCalculator(base, fixedInvocationCost(1))
	ctx := tools.ContextWithMaxBudgetUSD(context.Background(), 1)

	stream, err := metered.SendMessage(ctx, "answer")
	if err != nil {
		t.Fatal(err)
	}
	resp, err := stream.Collect()
	if err != nil {
		t.Fatalf("final text at exact budget failed: %v", err)
	}
	if resp.Text != "complete" {
		t.Fatalf("response text = %q", resp.Text)
	}
}

func TestInvocationBudgetClientFailsClosedBeforeUnknownPriceRequest(t *testing.T) {
	base := testkit.NewMockClient()
	base.SetModel("private-model")
	metered := newInvocationBudgetClientWithCalculator(
		base,
		func(string, string, int, int, int) (float64, bool) { return 0, false },
	)
	ctx := tools.ContextWithMaxBudgetUSD(context.Background(), 1)

	if _, err := metered.SendMessage(ctx, "must not send"); !errors.Is(err, tools.ErrCostUnavailable) {
		t.Fatalf("SendMessage() error = %v, want ErrCostUnavailable", err)
	}
	if calls := base.Calls(); len(calls) != 0 {
		t.Fatalf("provider calls = %d, want 0", len(calls))
	}
}

func TestInvocationBudgetClientSerializesSiblingProviderRounds(t *testing.T) {
	base := testkit.NewMockClient()
	base.SetModel("glm-5.2")
	base.EnqueueText("one")
	base.EnqueueText("two")

	firstStarted := make(chan struct{})
	secondStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	var sends atomic.Int32
	base.OnSend = func(context.Context) {
		switch sends.Add(1) {
		case 1:
			close(firstStarted)
			<-releaseFirst
		case 2:
			close(secondStarted)
		}
	}

	metered := newInvocationBudgetClientWithCalculator(base, fixedInvocationCost(0.4))
	ctx := tools.ContextWithMaxBudgetUSD(context.Background(), 1)
	errs := make(chan error, 2)
	run := func(message string) {
		stream, err := metered.SendMessage(ctx, message)
		if err == nil {
			_, err = stream.Collect()
		}
		errs <- err
	}

	go run("first")
	<-firstStarted
	go run("second")

	select {
	case <-secondStarted:
		t.Fatal("second provider request started while first held the budget lease")
	case <-time.After(40 * time.Millisecond):
	}
	close(releaseFirst)

	select {
	case <-secondStarted:
	case <-time.After(time.Second):
		t.Fatal("second provider request did not start after first round completed")
	}
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatalf("metered request failed: %v", err)
		}
	}
	ledger, _ := tools.InvocationBudgetLedgerFromContext(ctx)
	_, spent := ledger.Snapshot()
	if spent != 0.8 {
		t.Fatalf("shared spend = %v, want 0.8", spent)
	}
}

type budgetMutationProbeTool struct {
	calls atomic.Int32
}

func (t *budgetMutationProbeTool) Name() string        { return "write" }
func (t *budgetMutationProbeTool) Description() string { return "mutation probe" }
func (t *budgetMutationProbeTool) Declaration() *genai.FunctionDeclaration {
	return &genai.FunctionDeclaration{Name: t.Name()}
}
func (t *budgetMutationProbeTool) Validate(map[string]any) error { return nil }
func (t *budgetMutationProbeTool) Execute(context.Context, map[string]any) (tools.ToolResult, error) {
	t.calls.Add(1)
	return tools.NewSuccessResult("mutated"), nil
}

func TestAgentBudgetFailurePairsToolCallWithoutExecutingIt(t *testing.T) {
	base := testkit.NewMockClient()
	base.SetModel("glm-5.2")
	base.EnqueueScript(testkit.ResponseScript{Chunks: []client.ResponseChunk{
		{FunctionCalls: []*genai.FunctionCall{{
			ID: "write-1", Name: "write", Args: map[string]any{"path": "x"},
		}}},
		{Done: true, InputTokens: 10, OutputTokens: 5},
	}})
	metered := newInvocationBudgetClientWithCalculator(base, fixedInvocationCost(1))
	probe := &budgetMutationProbeTool{}
	registry := tools.NewRegistry()
	if err := registry.Register(probe); err != nil {
		t.Fatal(err)
	}

	a := NewAgent(AgentTypeGeneral, nil, registry, t.TempDir(), 2, "", nil, nil)
	a.client = metered
	result, err := a.Run(
		tools.ContextWithMaxBudgetUSD(context.Background(), 1),
		"change a file",
	)
	if !errors.Is(err, tools.ErrBudgetExceeded) {
		t.Fatalf("Run() error = %v, want ErrBudgetExceeded", err)
	}
	if probe.calls.Load() != 0 {
		t.Fatalf("mutation tool executed %d times", probe.calls.Load())
	}
	if result == nil || result.Status != AgentStatusFailed {
		t.Fatalf("result = %+v", result)
	}

	a.stateMu.RLock()
	history := append([]*genai.Content(nil), a.history...)
	a.stateMu.RUnlock()
	if len(history) < 3 {
		t.Fatalf("history too short: %+v", history)
	}
	modelCall := history[len(history)-3]
	toolResult := history[len(history)-2]
	terminal := history[len(history)-1]
	if modelCall.Role != genai.RoleModel || toolResult.Role != genai.RoleUser ||
		terminal.Role != genai.RoleModel {
		t.Fatalf("terminal history roles = %v/%v/%v",
			modelCall.Role, toolResult.Role, terminal.Role)
	}
	if len(toolResult.Parts) != 1 || toolResult.Parts[0].FunctionResponse == nil ||
		toolResult.Parts[0].FunctionResponse.ID != "write-1" {
		t.Fatalf("synthetic tool result = %+v", toolResult)
	}
}

type budgetRunnerClient struct {
	*testkit.MockClient
}

type auxiliaryCloneProbeClient struct {
	*testkit.MockClient
	lastClone *auxiliaryCloneProbeClient
}

func (c *auxiliaryCloneProbeClient) CloneForAuxiliaryClient() (client.Client, bool) {
	clone := &auxiliaryCloneProbeClient{MockClient: testkit.NewMockClient()}
	clone.SetModel(c.GetModel())
	clone.SetTools(c.GetTools())
	clone.SetSystemInstruction(c.SystemInstruction())
	clone.SetTurnContext(c.TurnContext())
	clone.SetThinkingBudget(c.ThinkingBudget())
	c.lastClone = clone
	return clone, true
}

func TestInvocationBudgetClientAuxiliaryCloneIsIsolatedAndMetered(t *testing.T) {
	base := &auxiliaryCloneProbeClient{MockClient: testkit.NewMockClient()}
	base.SetModel("glm-5.2")
	base.SetTools([]*genai.Tool{{FunctionDeclarations: []*genai.FunctionDeclaration{{Name: "write"}}}})
	base.SetSystemInstruction("foreground system")
	base.SetTurnContext("foreground turn")
	base.SetThinkingBudget(8192)
	metered := newInvocationBudgetClientWithCalculator(base, fixedInvocationCost(1))

	got, isolated := client.CloneForAuxiliary(metered)
	if !isolated {
		t.Fatal("metered wrapper was not isolated")
	}
	aux, ok := got.(*invocationBudgetClient)
	if !ok || aux == metered {
		t.Fatalf("auxiliary client = %T %p, want distinct invocationBudgetClient", got, got)
	}
	clone := base.lastClone
	if clone == nil || aux.base != clone {
		t.Fatalf("auxiliary base = %T, clone = %p", aux.base, clone)
	}
	if len(clone.GetTools()) != 0 || clone.SystemInstruction() != "" ||
		clone.TurnContext() != "" || clone.ThinkingBudget() != 0 {
		t.Fatalf("auxiliary state leaked: tools=%d system=%q turn=%q thinking=%d",
			len(clone.GetTools()), clone.SystemInstruction(), clone.TurnContext(), clone.ThinkingBudget())
	}
	if len(base.GetTools()) != 1 || base.SystemInstruction() == "" ||
		base.TurnContext() == "" || base.ThinkingBudget() != 8192 {
		t.Fatal("foreground base was mutated while cloning auxiliary client")
	}

	clone.EnqueueText("semantic result")
	ctx := tools.ContextWithMaxBudgetUSD(context.Background(), 2)
	stream, err := aux.SendMessage(ctx, "reflect")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stream.Collect(); err != nil {
		t.Fatal(err)
	}
	ledger, _ := tools.InvocationBudgetLedgerFromContext(ctx)
	limit, spent := ledger.Snapshot()
	if limit != 2 || spent != 1 {
		t.Fatalf("auxiliary budget = limit %v spent %v, want 2/1", limit, spent)
	}

	reflector := NewReflector()
	reflector.SetClient(metered)
	if reflector.client == metered {
		t.Fatal("reflector retained the foreground metered wrapper")
	}
	if _, ok := reflector.client.(*invocationBudgetClient); !ok {
		t.Fatalf("reflector client = %T, want invocationBudgetClient", reflector.client)
	}
}

func (c *budgetRunnerClient) GetProvider() string { return "glm" }
func (c *budgetRunnerClient) WithModel(string) client.Client {
	return c
}

type budgetTaskRunnerAdapter struct {
	runner *Runner
}

func (a budgetTaskRunnerAdapter) ResolveSkillModelSettings(model, effort string) (string, string, error) {
	return a.runner.ResolveSkillModelSettings(model, effort)
}

func (a budgetTaskRunnerAdapter) Spawn(
	ctx context.Context, agentType, prompt string, maxTurns int, model string,
) (string, error) {
	return a.runner.Spawn(ctx, agentType, prompt, maxTurns, model)
}
func (a budgetTaskRunnerAdapter) SpawnAsync(
	ctx context.Context, agentType, prompt string, maxTurns int, model string,
) string {
	return a.runner.SpawnAsync(ctx, agentType, prompt, maxTurns, model)
}
func (a budgetTaskRunnerAdapter) SpawnAsyncWithStreaming(
	ctx context.Context,
	agentType, prompt string,
	maxTurns int,
	model string,
	onText func(string),
	_ func(string, *tools.AgentProgress),
) string {
	return a.runner.SpawnAsyncWithStreaming(
		ctx, agentType, prompt, maxTurns, model, onText, nil)
}
func (a budgetTaskRunnerAdapter) Resume(
	ctx context.Context, agentID, prompt string,
) (string, error) {
	return a.runner.Resume(ctx, agentID, prompt)
}
func (a budgetTaskRunnerAdapter) ResumeAsync(
	ctx context.Context, agentID, prompt string,
) (string, error) {
	return a.runner.ResumeAsync(ctx, agentID, prompt)
}
func (a budgetTaskRunnerAdapter) GetResult(agentID string) (tools.AgentResult, bool) {
	result, ok := a.runner.GetResult(agentID)
	if !ok || result == nil {
		return tools.AgentResult{}, false
	}
	return tools.AgentResult{
		AgentID:       result.AgentID,
		Type:          string(result.Type),
		Model:         result.Model,
		Provider:      result.Provider,
		EstimatedCost: result.EstimatedCost,
		CostTracked:   result.CostTracked,
		Status:        string(result.Status),
		Output:        result.Output,
		Error:         result.Error,
		Duration:      result.Duration,
		Completed:     result.Completed,
		OutputFile:    result.OutputFile,
		PolicyBlock:   result.PolicyBlock,
	}, true
}

func TestTaskToolAndRunnerInheritOneInvocationBudget(t *testing.T) {
	base := &budgetRunnerClient{MockClient: testkit.NewMockClient()}
	base.SetModel("glm-5.2")
	// GLM-5.2 output costs $4.40 / 1M tokens. Keep a 62,500-token
	// completion at the exact estimated cost limit, independent of pricing.
	budget := contextmgr.NewTokenCounter(nil, "glm-5.2", nil).CalculateCost(0, 62_500)
	base.EnqueueScript(testkit.ResponseScript{Chunks: []client.ResponseChunk{
		{FunctionCalls: []*genai.FunctionCall{{
			ID: "write-1", Name: "write", Args: map[string]any{"path": "x"},
		}}},
		{Done: true, InputTokens: 0, OutputTokens: 62_500},
	}})

	probe := &budgetMutationProbeTool{}
	registry := tools.NewRegistry()
	if err := registry.Register(probe); err != nil {
		t.Fatal(err)
	}
	runner := NewRunner(context.Background(), base, registry, t.TempDir())
	typeRegistry := NewAgentTypeRegistry()
	runner.SetTypeRegistry(typeRegistry)

	task := tools.NewTaskTool()
	task.SetRunner(budgetTaskRunnerAdapter{runner: runner})
	task.SetAgentTypeProvider(typeRegistry)
	task.SetBackgroundAllowed(false)
	ctx := tools.ContextWithMaxBudgetUSD(context.Background(), budget)
	result, err := task.Execute(ctx, map[string]any{
		"prompt":        "change a file",
		"subagent_type": "general",
		"max_turns":     2,
	})
	if err != nil {
		t.Fatalf("task.Execute() error = %v", err)
	}
	if !result.Success {
		t.Fatalf("task result = %+v", result)
	}
	if probe.calls.Load() != 0 {
		t.Fatalf("delegated mutation executed %d times", probe.calls.Load())
	}
	if !strings.Contains(result.Content, "maximum cost budget reached") {
		t.Fatalf("task result did not preserve typed child failure: %q", result.Content)
	}
	ledger, _ := tools.InvocationBudgetLedgerFromContext(ctx)
	limit, spent := ledger.Snapshot()
	if limit != budget || spent != budget {
		t.Fatalf("shared ledger = limit %v spent %v, want %v/%v", limit, spent, budget, budget)
	}
	if calls := base.Calls(); len(calls) != 1 {
		t.Fatalf("provider calls = %d, want 1", len(calls))
	}
}

func TestRunnerBindsPlannerAndReflectorToMeteredAgentClient(t *testing.T) {
	base := &budgetRunnerClient{MockClient: testkit.NewMockClient()}
	base.SetModel("glm-5.2")
	runner := NewRunner(context.Background(), base, tools.NewRegistry(), t.TempDir())
	runner.SetTreePlanner(NewTreePlanner(
		DefaultTreePlannerConfig(), nil, NewReflector(), base))

	ctx := tools.ContextWithMaxBudgetUSD(context.Background(), 1)
	configured := runner.newConfiguredAgent(
		ctx, runner.snapshotAgentDeps(), "general", 2, "", nil)
	metered, ok := client.RequestSettingsBase(configured.client).(*invocationBudgetClient)
	if !ok || metered == nil {
		t.Fatalf("configured client = %T, want invocationBudgetClient", configured.client)
	}
	if configured.treePlanner == nil || configured.treePlanner.client != configured.client {
		t.Fatalf("planner client = %T, agent client = %T",
			configured.treePlanner.client, configured.client)
	}
	if configured.treePlanner.reflector != configured.reflector {
		t.Fatal("planner retained prototype reflector instead of metered agent reflector")
	}
}

type namedProviderClient struct {
	*testkit.MockClient
	provider string
}

func (c *namedProviderClient) GetProvider() string { return c.provider }

func TestSubAgentBudgetNeverReachesUnpricedFallback(t *testing.T) {
	outage := &client.HTTPError{StatusCode: 503, Message: "service unavailable"}
	for _, budget := range []float64{0, 1} {
		primary := &namedProviderClient{testkit.NewMockClient().EnqueueStartupError(outage), "glm"}
		primary.SetModel("glm-5.2")
		// A subscription provider has no tariff, whatever its model ID says.
		fallback := &namedProviderClient{testkit.NewMockClient().EnqueueText("served"), "kimi"}
		fallback.SetModel("glm-5.2")
		chain, err := client.NewFallbackClient([]client.Client{primary, fallback}, []string{"glm", "kimi"})
		if err != nil {
			t.Fatal(err)
		}
		ctx := t.Context()
		if budget > 0 {
			ctx = tools.ContextWithMaxBudgetUSD(ctx, budget)
		}
		stream, err := newInvocationBudgetClient(chain).SendMessageWithHistory(ctx, nil, "work")
		if err == nil {
			_, err = stream.CollectContext(ctx)
		}
		if budget == 0 {
			if err != nil || len(fallback.Calls()) != 1 {
				t.Fatalf("fallback without a budget: calls=%d err=%v", len(fallback.Calls()), err)
			}
		} else if len(fallback.Calls()) != 0 || !errors.Is(err, outage) {
			t.Fatalf("budgeted fallback: calls=%d err=%v", len(fallback.Calls()), err)
		}
	}
}

func TestSubAgentBudgetUsesPricedProviderBehindUnpricedOne(t *testing.T) {
	// Health ordering can put a provider without a tariff first.
	unpriced := &namedProviderClient{testkit.NewMockClient(), "kimi"}
	priced := &namedProviderClient{testkit.NewMockClient().EnqueueText("served"), "glm"}
	priced.SetModel("glm-5.2")
	chain, err := client.NewFallbackClient([]client.Client{unpriced, priced}, []string{"kimi", "glm"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := tools.ContextWithMaxBudgetUSD(t.Context(), 1)
	wrapped := client.WithRequestSettings(newInvocationBudgetClient(chain), func() client.RequestSettings { return client.RequestSettings{} })
	if !client.HasPricedCandidate(wrapped, newInvocationBudgetClientWithCalculator(chain, defaultInvocationCostCalculator).priced) {
		t.Error("wrappers hide the priced candidate")
	}
	stream, err := wrapped.SendMessageWithHistory(ctx, nil, "work")
	if err != nil {
		t.Fatalf("a priced provider was available: %v", err)
	}
	response, err := stream.CollectContext(ctx)
	if err != nil || response.Text != "served" || len(unpriced.Calls()) != 0 {
		t.Fatalf("response=%+v unpriced calls=%d err=%v", response, len(unpriced.Calls()), err)
	}
}
