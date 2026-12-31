package app

import (
	"bytes"
	"encoding/json"
	"io"
	"reflect"
	"strings"
	"testing"

	"gokin/internal/chat"
	"gokin/internal/client"
	appcontext "gokin/internal/context"
	"gokin/internal/lifecycle"
	"gokin/internal/testkit"
)

func TestLocalReportsPreservePendingRecoveryAndReturnNativeJSON(t *testing.T) {
	provider, err := client.NewAnthropicClient(client.AnthropicConfig{
		Provider: "kimi", Model: "k3.1-pro", APIKey: "fixture", BaseURL: "http://127.0.0.1:1",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer provider.Close()
	a, executor := newHeadlessPolicyTestApp(t, testkit.NewMockClient(), &appHeadlessScriptedTool{name: "read"})
	a.client = provider
	executor.SetClient(provider)
	a.config.Model.Name, a.config.Model.Provider, a.config.Context.MaxInputTokens = "k3.1-pro", "kimi", 262144
	id := a.session.GetID()
	a.session.AddUserMessage("interrupted turn")
	a.session.AddSDKModelUsage(id, "k3.1-pro", chat.SDKModelUsage{InputTokens: 8, CacheReadInputTokens: 7, CacheCreationInputTokens: 3, OutputTokens: 5, Provider: "kimi", CostBasis: "unknown"}, 0)
	if !a.session.AddPendingRecovery(validSerializedRecovery("recovery-1", id, chat.PendingRecoveryScheduled), "") {
		t.Fatal("add pending recovery")
	}
	pending, usage := a.session.GetPendingRecoveries(), a.session.SDKUsage()
	before, _, _ := a.session.GetHistoryWithIdentity()
	for _, prompt := range []string{" /UsAgE ", "/context", "/usage unexpected", "/CONTEXT extra"} {
		t.Run(prompt, func(t *testing.T) {
			var out bytes.Buffer
			report, err := a.RunHeadlessWithOptions(t.Context(), prompt, HeadlessOptions{OutputFormat: HeadlessOutputJSON, Stdout: &out, Stderr: io.Discard})
			var wire HeadlessResult
			if err := json.Unmarshal(out.Bytes(), &wire); err != nil {
				t.Fatal(err)
			}
			if report.Usage.ModelRounds != 0 || wire.SessionID != id {
				t.Fatalf("report %s", out.String())
			}
			switch {
			case len(strings.Fields(prompt)) > 1:
				if err == nil || wire.Error == nil || wire.Error.Kind != "command" {
					t.Fatalf("bad argument was not a command error: %s, %v", out.String(), err)
				}
			case strings.EqualFold(strings.TrimSpace(prompt), "/usage"):
				if err != nil || wire.UsageReport == nil || wire.UsageReport.TotalTokens != 23 || wire.UsageReport.CostTracked || strings.Contains(wire.Result, "$0.") || wire.ContextUsage != nil {
					t.Fatalf("wrong usage report: %s, %v", out.String(), err)
				}
			default:
				if err != nil || wire.UsageReport != nil || wire.ContextUsage["raw_max_tokens"] != float64(262144) || wire.ContextUsage["model"] != "k3.1-pro" {
					t.Fatalf("wrong context report: %s, %v", out.String(), err)
				}
			}
			after, _, _ := a.session.GetHistoryWithIdentity()
			if !reflect.DeepEqual(before, after) || !reflect.DeepEqual(pending, a.session.GetPendingRecoveries()) || !reflect.DeepEqual(usage, a.session.SDKUsage()) {
				t.Fatal("local report changed conversation, recovery, or usage")
			}
		})
	}
}

func TestLocalReportDoesNotConsumeSessionStartMessage(t *testing.T) {
	worker := testkit.NewMockClient().EnqueueText("first").EnqueueText("second")
	a := newGoalTestApp(t, worker, testkit.NewMockClient())
	installSessionStartSettings(t, a, sessionStartCommand("startup", `printf '%s' '{"hookSpecificOutput":{"initialUserMessage":"queued startup message"}}'`))
	opts := HeadlessOptions{OutputFormat: HeadlessOutputJSON, Stdout: io.Discard, Stderr: io.Discard, MaxTurns: 2}
	got, err := a.RunHeadlessWithOptions(t.Context(), "/usage", opts)
	if err != nil || got.UsageReport == nil || got.UsageReport.Recorded || len(worker.Calls()) != 0 {
		t.Fatalf("report ran startup turn: %+v, %v", got, err)
	}
	got, err = a.RunHeadlessWithOptions(t.Context(), "explicit followup", opts)
	calls := worker.Calls()
	if err != nil || len(calls) != 2 || !strings.Contains(calls[0].Message, "queued startup message") || !strings.Contains(calls[1].Message, "explicit followup") || got.Result != "second" {
		t.Fatalf("startup prompt lost after report: %+v, %v, calls=%v", got, err, calls)
	}
}

func TestHeadlessContextReportMeasuresNextRequest(t *testing.T) {
	provider, err := client.NewAnthropicClient(client.AnthropicConfig{
		Provider: "glm", Model: "glm-5.3", APIKey: "fixture", BaseURL: "http://127.0.0.1:1",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer provider.Close()
	a, executor := newHeadlessPolicyTestApp(t, testkit.NewMockClient(), &appHeadlessScriptedTool{name: "read"})
	a.client = provider
	executor.SetClient(provider)
	a.config.Model.Provider, a.config.Model.Name = "glm", "glm-5.3"
	a.promptBuilder = appcontext.NewPromptBuilder(a.workDir, &appcontext.ProjectInfo{})
	report, err := a.RunHeadlessWithOptions(t.Context(), "/context", HeadlessOptions{OutputFormat: HeadlessOutputJSON, Stdout: io.Discard, Stderr: io.Discard})
	if err != nil || report.Usage.ModelRounds != 0 {
		t.Fatalf("context report: %+v, %v", report, err)
	}
	if a.session.GetSystemInstruction() != "" || a.session.MessageCount() != 0 {
		t.Fatal("context report changed the session")
	}
	for _, row := range report.ContextUsage["categories"].([]map[string]any)[:2] {
		if row["tokens"].(int) <= 0 {
			t.Fatalf("report omitted the next request's %v: %v", row["name"], report.Result)
		}
	}
	a.prepareHeadlessRuntime(false)
	want, err := a.ContextUsageReport(t.Context())
	if err != nil || report.Result != want {
		t.Fatalf("report = %s\nnext request = %s\n%v", report.Result, want, err)
	}
}

func TestHeadlessContextReportAfterClientReplacement(t *testing.T) {
	a, executor := newHeadlessPolicyTestApp(t, testkit.NewMockClient(), &appHeadlessScriptedTool{name: "read"})
	a.config.Model.Provider, a.config.Model.Name = "glm", "glm-5.3"
	a.promptBuilder = appcontext.NewPromptBuilder(a.workDir, &appcontext.ProjectInfo{})
	report := func() string {
		t.Helper()
		result, err := a.RunHeadlessWithOptions(t.Context(), "/context", HeadlessOptions{OutputFormat: HeadlessOutputJSON, Stdout: io.Discard, Stderr: io.Discard})
		if err != nil {
			t.Fatal(err)
		}
		return result.Result
	}
	install := func() {
		provider, err := client.NewAnthropicClient(client.AnthropicConfig{
			Provider: "glm", Model: "glm-5.3", APIKey: "fixture", BaseURL: "http://127.0.0.1:1",
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { provider.Close() })
		a.client = provider
		executor.SetClient(provider)
	}
	install()
	want := report()
	// A model or effort change installs a client that has sent nothing yet,
	// although this conversation already had a response.
	install()
	a.client.SetSystemInstruction("partial")
	a.sdkAPIUsage = sdkContextAPIUsage{lineage: a.captureConversationLineage(), tokens: map[string]any{"input_tokens": 1}}
	if got := report(); firstContextRows(got) != firstContextRows(want) {
		t.Fatalf("after client replacement:\n%s\nwant:\n%s", got, want)
	}
}

// firstContextRows drops the last-request usage, which only a served turn has.
func firstContextRows(report string) string {
	var rows []string
	for line := range strings.Lines(report) {
		if strings.Contains(line, "System prompt") || strings.Contains(line, "tool") || strings.Contains(line, "Tool") {
			rows = append(rows, strings.TrimSpace(line))
		}
	}
	return strings.Join(rows, "\n")
}

func TestStreamedInputTurnDoesNotStartShutdown(t *testing.T) {
	a, _ := newHeadlessPolicyTestApp(t, testkit.NewMockClient().EnqueueText("first").EnqueueText("second"), &appHeadlessScriptedTool{name: "read"})
	for _, stream := range []*HeadlessStreamState{nil, NewHeadlessStreamState()} {
		trace := lifecycle.New(io.Discard)
		if _, err := a.RunHeadlessWithOptions(t.Context(), "hello", HeadlessOptions{
			OutputFormat: HeadlessOutputStreamJSON, Stdout: io.Discard, Stderr: io.Discard, Lifecycle: trace, StreamState: stream,
		}); err != nil {
			t.Fatal(err)
		}
		_, shutdown := trace.Snapshot().PhasesMS["shutdown.background_control"]
		if shutdown != (stream == nil) {
			t.Fatalf("streamed input=%v, shutdown started=%v", stream != nil, shutdown)
		}
		if stream != nil {
			if err := a.CloseSDKBackgroundTasks(t.Context(), stream); err != nil {
				t.Fatal(err)
			}
			if _, closing := trace.Snapshot().PhasesMS["shutdown.background_tasks_close"]; !closing {
				t.Fatal("closing the connection did not start shutdown")
			}
		}
	}
}
