package agent

import (
	"context"
	"errors"
	"testing"

	"gokin/internal/client"
	"gokin/internal/testkit"
	"gokin/internal/tools"
)

type providerMockClient struct {
	*testkit.MockClient
	provider string
}

func (c *providerMockClient) GetProvider() string { return c.provider }

func TestAgentModelAliasesStayOnProvider(t *testing.T) {
	for _, tc := range []struct{ provider, current, alias, want string }{
		{"kimi", "k3.1-pro", "fast", "k3.2-flash"},
		{"kimi", "k3.2-flash", "pro", "k3.1-pro"},
		{"kimi", "k3.1-pro-highspeed", "", "k3.1-pro-highspeed"},
		{"deepseek", "deepseek-v4-pro", "flash", "deepseek-flash"},
		{"deepseek", "deepseek-flash", "strong", "deepseek-v4-pro"},
		{"ollama", "kimi-k2:latest", "fast", "kimi-k2:latest"},
		{"ollama", "qwen3:8b", "pro", "qwen3:8b"},
		{"glm", "glm-5.4", "fast", "glm-5.3-flash"},
	} {
		c := &providerMockClient{MockClient: testkit.NewMockClient(), provider: tc.provider}
		c.SetModel(tc.current)
		if model, err := resolveAgentModelName(c, tc.alias); err != nil || model != tc.want {
			t.Errorf("%s/%s: %s -> %s, %v, want %s", tc.provider, tc.current, tc.alias, model, err, tc.want)
		}
	}
}

func TestRecordResponseUsageIncludesCachedInput(t *testing.T) {
	a := &Agent{}

	a.stateMu.Lock()
	a.recordResponseUsageLocked(&client.Response{
		InputTokens:          10_000,
		OutputTokens:         500,
		CacheReadInputTokens: 8_000,
	})
	a.recordResponseUsageLocked(&client.Response{
		InputTokens:              12_000,
		OutputTokens:             600,
		CacheReadInputTokens:     20_000,
		CacheCreationInputTokens: 1_000,
	})
	a.stateMu.Unlock()

	if a.usageInputTokens != 51_000 {
		t.Fatalf("input usage = %d, want 51000 (raw + cache read + creation)", a.usageInputTokens)
	}
	if a.usageOutputTokens != 1_100 {
		t.Fatalf("output usage = %d, want 1100", a.usageOutputTokens)
	}
	if a.usageCacheReadTokens != 28_000 {
		t.Fatalf("cache-read usage = %d, want 28000", a.usageCacheReadTokens)
	}
}

func TestRecordResponseUsageSanitizesNegativeMetadata(t *testing.T) {
	a := &Agent{}
	a.stateMu.Lock()
	a.recordResponseUsageLocked(&client.Response{
		InputTokens:          -1,
		OutputTokens:         -2,
		CacheReadInputTokens: -3,
	})
	a.recordResponseUsageLocked(nil)
	a.stateMu.Unlock()

	if a.usageInputTokens != 0 || a.usageOutputTokens != 0 || a.usageCacheReadTokens != 0 {
		t.Fatalf("negative usage changed ledger: in=%d out=%d cache=%d",
			a.usageInputTokens, a.usageOutputTokens, a.usageCacheReadTokens)
	}
}

func TestRecordResponseUsagePricesEachProviderRound(t *testing.T) {
	mock := testkit.NewMockClient()
	mock.SetModel("glm-5")
	identified := &providerMockClient{MockClient: mock, provider: "glm"}
	a := &Agent{client: identified}

	a.stateMu.Lock()
	a.recordResponseUsageLocked(&client.Response{
		InputTokens:          0,
		CacheReadInputTokens: 1_000_000,
	}) // cached GLM-5 input: $0.20
	identified.provider = "deepseek"
	mock.SetModel("deepseek-v4-pro")
	a.recordResponseUsageLocked(&client.Response{
		InputTokens: 1_000_000,
	}) // DeepSeek peak input: $1.32
	a.stateMu.Unlock()

	if !a.usageCostTracked || a.usageEstimatedCost != 1.52 {
		t.Fatalf("mixed-provider ledger = tracked %v cost %v, want 1.52",
			a.usageCostTracked, a.usageEstimatedCost)
	}
}

func TestAgentResultCarriesResolvedClientModel(t *testing.T) {
	mock := testkit.NewMockClient()
	mock.SetModel("primary-model")
	mock.EnqueueText("done")
	identified := &providerMockClient{MockClient: mock, provider: "glm"}
	// Simulate a fallback switch during the request. Identity captured before
	// executeLoop would incorrectly retain glm/primary-model.
	mock.OnSend = func(context.Context) {
		identified.provider = "deepseek"
		mock.SetModel("resolved-provider-model")
	}

	a := NewAgent(AgentTypeGeneral, nil, tools.NewRegistry(), t.TempDir(), 2, "requested-alias", nil, nil)
	// NewAgent was intentionally constructed without a client to avoid cloning
	// the scripted mock; inject the isolated resolved client used by Run.
	a.client = identified
	result, err := a.Run(context.Background(), "finish")
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if result.Model != "resolved-provider-model" {
		t.Fatalf("result.Model = %q, want resolved-provider-model", result.Model)
	}
	if result.Provider != "deepseek" {
		t.Fatalf("result.Provider = %q, want deepseek", result.Provider)
	}
}

func TestAgentResultAccountsUsageBeforeStreamError(t *testing.T) {
	mock := testkit.NewMockClient()
	mock.SetModel("glm-5")
	mock.EnqueueScript(testkit.ResponseScript{Chunks: []client.ResponseChunk{
		{InputTokens: 1_000, OutputTokens: 25, CacheReadInputTokens: 700},
		{Error: errors.New("terminal invalid request"), Done: true},
	}})
	a := NewAgent(AgentTypeGeneral, nil, tools.NewRegistry(), t.TempDir(), 2, "", nil, nil)
	a.client = &providerMockClient{MockClient: mock, provider: "glm"}

	result, err := a.Run(context.Background(), "fail after usage")
	if err == nil {
		t.Fatal("Run() error = nil, want stream failure")
	}
	if result.InputTokens != 1_700 || result.OutputTokens != 25 || result.CacheReadInputTokens != 700 {
		t.Fatalf("partial-error agent result = %+v", result)
	}
	if !result.CostTracked || result.EstimatedCost <= 0 {
		t.Fatalf("partial-error cost = tracked %v cost %v", result.CostTracked, result.EstimatedCost)
	}
}
