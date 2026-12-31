package app

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"gokin/internal/client"
	"gokin/internal/commands"
	"gokin/internal/testkit"
)

func TestSDKContextSlashCommandEmitsReportWithoutModelTurn(t *testing.T) {
	const model = "glm-5.3-flash"
	const window = 50
	provider, err := client.NewAnthropicClient(client.AnthropicConfig{
		Provider: "glm", Model: model, APIKey: "fixture", BaseURL: "http://127.0.0.1:1",
		MaxRetries: 1, HTTPTimeout: time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	mock := testkit.NewMockClient()
	a, executor := newHeadlessPolicyTestApp(t, mock, &appHeadlessScriptedTool{name: "read"})
	a.config.Model.Provider, a.config.Model.Name, a.config.Context.MaxInputTokens = "glm", model, window
	a.client = provider
	executor.SetClient(provider)
	provider.SetSystemInstruction(strings.Repeat("Historical system instructions. ", 50))
	a.session.AddUserMessage("Existing user prompt.")
	a.session.AddModelMessage("Existing model reply.")
	a.commandHandler = commands.NewHandler()
	a.prepareHeadlessContextReport(t.Context(), false)
	interactive, err := a.commandHandler.Execute(t.Context(), "context", nil, a)
	if err != nil {
		t.Fatal(err)
	}

	before, _, _ := a.session.GetHistoryWithIdentity()
	control, err := a.sdkContextUsage(t.Context(), json.RawMessage(`"summary"`))
	if err != nil {
		t.Fatal(err)
	}
	var wire bytes.Buffer
	result, err := a.RunHeadlessWithOptions(t.Context(), "/context", HeadlessOptions{
		SDKProtocol: true, OutputFormat: HeadlessOutputStreamJSON, Stdout: &wire, Stderr: io.Discard,
	})
	if err != nil || result.Status != "success" || result.Usage.ModelRounds != 0 || result.Result != interactive {
		t.Fatalf("context result = %+v, %v\n%s", result, err, &wire)
	}
	after, _, _ := a.session.GetHistoryWithIdentity()
	if len(before) != len(after) {
		t.Fatalf("context command recorded a model turn: before=%d, after=%d", len(before), len(after))
	}
	var reports int
	decoder := json.NewDecoder(&wire)
	for decoder.More() {
		var frame struct {
			Type   string          `json:"type"`
			Parent *string         `json:"parent_tool_use_id"`
			Report json.RawMessage `json:"context_usage"`
			Body   struct {
				Model   string `json:"model"`
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"message"`
		}
		if err := decoder.Decode(&frame); err != nil {
			t.Fatal(err)
		}
		if frame.Type != "assistant" {
			continue
		}
		reports++
		if frame.Parent != nil || frame.Body.Model != model || len(frame.Body.Content) != 1 ||
			frame.Body.Content[0].Text != result.Result || !strings.Contains(result.Result, "| Category | Tokens |") {
			t.Fatalf("assistant report = %+v, result = %q", frame, result.Result)
		}
		var report struct {
			Model   string  `json:"model"`
			Used    int     `json:"total_tokens"`
			Window  int     `json:"raw_max_tokens"`
			Percent float64 `json:"percentage"`
			Over    struct {
				Tokens int    `json:"tokens_over"`
				Kind   string `json:"kind"`
			} `json:"over_limit"`
			Categories []map[string]any `json:"categories"`
			MCPTools   []any            `json:"mcp_tools"`
			Memory     []any            `json:"memory_files"`
			Agents     []any            `json:"agents"`
		}
		if err := json.Unmarshal(frame.Report, &report); err != nil {
			t.Fatal(err)
		}
		if report.Model != model || report.Used != control["totalTokens"] || report.Window != window ||
			report.Percent != control["percentage"] || report.Over.Tokens != report.Used-window ||
			report.Over.Kind != "compaction_window" || len(report.Categories) == 0 ||
			report.MCPTools == nil || report.Memory == nil || report.Agents == nil {
			t.Fatalf("context usage = %+v, control used=%v percentage=%v", report, control["totalTokens"], control["percentage"])
		}
		if _, exists := report.Categories[0]["color"]; exists {
			t.Fatalf("slash context categories include control display fields: %v", report.Categories)
		}
	}
	if reports != 1 {
		t.Fatalf("got %d assistant reports", reports)
	}
}
