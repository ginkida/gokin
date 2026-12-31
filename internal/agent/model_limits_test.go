package agent

import (
	"strings"
	"testing"

	"gokin/internal/client"
	"gokin/internal/config"
	ctxmgr "gokin/internal/context"
	"gokin/internal/testkit"
	"gokin/internal/tools"
)

type localModelClient struct {
	*testkit.MockClient
	model string
}

func (*localModelClient) GetProvider() string { return "ollama" }
func (c *localModelClient) GetModel() string  { return c.model }
func (c *localModelClient) WithModel(model string) client.Client {
	return &localModelClient{MockClient: c.MockClient, model: model}
}

func TestAgentContextLimitsFollowTheServedModel(t *testing.T) {
	const window = 32768
	cfg := &config.ContextConfig{ModelWindows: map[string]int{"ollama/qwen3:8b": window}}
	for _, requested := range []string{"", "sonnet", "qwen3:8b"} {
		t.Run("model="+requested, func(t *testing.T) {
			base := &localModelClient{MockClient: testkit.NewMockClient(), model: "qwen3:8b"}
			static := NewAgent(AgentTypeGeneral, base, tools.NewRegistry(), t.TempDir(), 1, requested, nil, cfg)
			dynamic := NewAgentWithDynamicType(&DynamicAgentType{Name: "custom"}, base, tools.NewRegistry(), t.TempDir(), 1, requested, nil, cfg)
			for name, counter := range map[string]*ctxmgr.TokenCounter{"static": static.tokenCounter, "dynamic": dynamic.tokenCounter} {
				if got := counter.GetLimits().MaxInputTokens; got != window {
					t.Errorf("%s agent input limit = %d, want the configured %d", name, got, window)
				}
			}
		})
	}
}

func TestAgentContextLimitsFollowFailover(t *testing.T) {
	const window = 8192
	outage := &client.HTTPError{StatusCode: 503, Message: "service unavailable"}
	hosted := &namedProviderClient{testkit.NewMockClient().EnqueueStartupError(outage), "glm"}
	hosted.SetModel("glm-5.2")
	local := &namedProviderClient{testkit.NewMockClient().EnqueueText("served"), "ollama"}
	local.SetModel("qwen3:8b")
	chain, err := client.NewFallbackClient([]client.Client{hosted, local}, []string{"glm", "ollama"})
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.ContextConfig{ModelWindows: map[string]int{"ollama/qwen3:8b": window}}
	history := buildHistory(20, strings.Repeat("filler text ", 200)) // about 12,000 tokens
	a, summary := compactionDecisionTestAgent(t, history, 0)
	summary.EnqueueText("Summary of earlier work.")
	a.client, a.ctxCfg = chain, cfg
	a.tokenCounter = ctxmgr.NewTokenCounter(chain, servedModelName(chain, ""), cfg)
	if err := a.checkAndSummarize(t.Context()); err != nil || len(a.history) != len(history) {
		t.Fatalf("compacted within the hosted window: %d messages, err=%v", len(a.history), err)
	}
	stream, err := chain.SendMessage(t.Context(), "work")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stream.CollectContext(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := a.checkAndSummarize(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(a.history) >= len(history) {
		t.Fatalf("history of %d messages would overflow the %d-token fallback window", len(a.history), window)
	}
	if got := a.GetContextHealth().MaxTokens; got != window {
		t.Fatalf("reported window = %d, want %d", got, window)
	}
}
