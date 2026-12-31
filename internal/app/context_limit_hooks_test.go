package app

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"gokin/internal/client"
	"gokin/internal/config"
	appcontext "gokin/internal/context"
	"gokin/internal/testkit"
	"gokin/internal/tools"
	"gokin/internal/ui"
	"google.golang.org/genai"
)

func TestContextLimitRecoveryHookRefusalPreservesProviderError(t *testing.T) {
	a, cancel, prompt, model := newNoCompactionTimeoutApp(t, 0)
	defer cancel()
	original := &client.HTTPError{StatusCode: 400, Message: "prompt is too long"}
	mock := testkit.NewMockClient().EnqueueError(original).EnqueueText("UNEXPECTED_RETRY")
	a.client = mock
	a.executor = tools.NewExecutor(a.registry, mock, time.Second)
	history := make([]*genai.Content, 20)
	for i := range history {
		history[i] = genai.NewContentFromText(strings.Repeat("retained decisions ", 25), genai.RoleUser)
	}
	a.session.SetHistory(history)
	a.contextManager = appcontext.NewContextManager(t.Context(), a.session, mock, &config.ContextConfig{MaxInputTokens: 2000})
	defer a.contextManager.Close()
	count := 0
	a.contextManager.SetCompactionHooks(appcontext.CompactionHooks{Before: func(ctx context.Context, event appcontext.CompactionEvent) (appcontext.CompactionPreparation, error) {
		count++
		return appcontext.CompactionPreparation{}, appcontext.CompactionBlock("do not discard original context")
	}})
	a.processMessageWithContext(t.Context(), prompt)
	if count == 0 || len(mock.Calls()) != 1 {
		t.Fatalf("blocked recovery retried: hooks=%d model=%d", count, len(mock.Calls()))
	}
	if len(a.session.GetHistory()) < len(history) {
		t.Fatal("blocked recovery truncated original context")
	}
	waitForAutoResumeUI(t, model, func(_ []ui.StatusUpdateMsg, hasError bool) bool { return hasError })
	model.mu.Lock()
	defer model.mu.Unlock()
	found := false
	for _, message := range model.msgs {
		if failure, ok := message.(ui.ErrorMsg); ok && errors.Is(error(failure), original) {
			found = true
		}
	}
	if !found {
		t.Fatal("original provider error was replaced by hook refusal")
	}
}

func TestContextLimitRecoveryKeepsCompletedToolResults(t *testing.T) {
	for _, blocked := range []bool{false, true} {
		t.Run(map[bool]string{false: "summarize", true: "compaction_refused"}[blocked], func(t *testing.T) {
			failure := &client.HTTPError{StatusCode: 400, Message: "prompt is too long"}
			call := &genai.FunctionCall{
				ID: "change-1", Name: "edit",
				Args: map[string]any{"file_path": "value.py", "old_string": "start", "new_string": "end"},
			}
			mock := testkit.NewMockClient().EnqueueScript(testkit.ResponseScript{Chunks: []client.ResponseChunk{
				{FunctionCalls: []*genai.FunctionCall{call}}, {Done: true, FinishReason: genai.FinishReasonStop},
			}}).EnqueueError(failure).EnqueueText("Summary of earlier work.").EnqueueText("Complete.")
			edit := &appHeadlessScriptedTool{name: "edit", results: []tools.ToolResult{tools.NewSuccessResult("change-on-disk")}}
			a, _ := newHeadlessPolicyTestApp(t, mock, edit)
			for range 10 {
				a.session.AddUserMessage(strings.Repeat("earlier details ", 30))
				a.session.AddModelMessage("acknowledged")
			}
			a.contextManager = appcontext.NewContextManager(t.Context(), a.session, mock,
				&config.ContextConfig{EnableAutoSummary: true, MaxInputTokens: 100000})
			defer a.contextManager.Close()
			a.contextManager.SetSummaryStrategy(appcontext.SummaryStrategy{
				InitialMessageCount: 2, RecentMessageCount: 4, MinMessagesForSummary: 4, MaxHistorySize: 1000,
			})
			if blocked {
				a.contextManager.SetCompactionHooks(appcontext.CompactionHooks{
					Before: func(context.Context, appcontext.CompactionEvent) (appcontext.CompactionPreparation, error) {
						return appcontext.CompactionPreparation{}, appcontext.CompactionBlock("keep original history")
					},
				})
			}
			result, err := a.RunHeadlessWithOptions(t.Context(), "Update value.py", HeadlessOptions{
				Stdout: io.Discard, Stderr: io.Discard, NoSelfReview: true,
			})
			calls := mock.Calls()
			if edit.CallCount() != 1 {
				t.Fatalf("edits=%d, want 1, err=%v calls=%d", edit.CallCount(), err, len(calls))
			}
			if blocked {
				if err == nil || len(calls) != 2 {
					t.Fatalf("blocked recovery: requests=%d, error=%v", len(calls), err)
				}
			} else {
				if err != nil || result.Result != "Complete." || len(calls) != 4 {
					t.Fatalf("requests=%d error=%v result=%q", len(calls), err, result.Result)
				}
				if !strings.Contains(calls[3].Message, "edit") || !strings.Contains(calls[3].Message, "without repeating") {
					t.Errorf("retry missing progress: %s", calls[3].Message)
				}
				assertRetainedEdit(t, calls[3].History, call.ID)
			}
			assertRetainedEdit(t, a.session.GetHistory(), call.ID)
		})
	}
}

func assertRetainedEdit(t *testing.T, history []*genai.Content, id string) {
	t.Helper()
	pairs := 0
	for i, m := range history {
		for _, part := range m.Parts {
			if r := part.FunctionResponse; r != nil && r.ID == id && r.Response["content"] == "change-on-disk" {
				if i == 0 || history[i-1].Parts[0].FunctionCall == nil || history[i-1].Parts[0].FunctionCall.ID != id {
					t.Fatal("orphan tool result")
				}
				pairs++
			}
		}
	}
	if pairs != 1 {
		t.Fatalf("found %d retained edit results, want 1", pairs)
	}
}

func TestContextLimitRecoveryGuidedSummaryAndOneRetry(t *testing.T) {
	a, cancel, prompt, _ := newNoCompactionTimeoutApp(t, 0)
	defer cancel()
	mock := testkit.NewMockClient().EnqueueError(&client.HTTPError{StatusCode: 400, Message: "prompt is too long"}).EnqueueText("RECOVERED_SUMMARY preserving all deployment decisions and API contracts.").EnqueueText("RECOVERY_COMPLETE")
	a.client = mock
	a.executor = tools.NewExecutor(a.registry, mock, time.Second)
	history := make([]*genai.Content, 20)
	for i := range history {
		history[i] = genai.NewContentFromText(strings.Repeat("prior deployment decisions ", 25), genai.RoleUser)
	}
	a.session.SetHistory(history)
	a.contextManager = appcontext.NewContextManager(t.Context(), a.session, mock, &config.ContextConfig{EnableAutoSummary: true, MaxInputTokens: 100000})
	defer a.contextManager.Close()
	a.contextManager.SetSummaryStrategy(appcontext.SummaryStrategy{InitialMessageCount: 2, RecentMessageCount: 2, MinMessagesForSummary: 2, MaxHistorySize: 1000})
	before, after := 0, 0
	a.contextManager.SetCompactionHooks(appcontext.CompactionHooks{Before: func(ctx context.Context, event appcontext.CompactionEvent) (appcontext.CompactionPreparation, error) {
		before++
		if event.Trigger != "auto" {
			t.Fatalf("wrong trigger: %v", event)
		}
		return appcontext.CompactionPreparation{Instructions: "RECOVERY_GUIDANCE"}, nil
	}, After: func(ctx context.Context, event appcontext.CompactionEvent) {
		after++
		if !strings.Contains(event.Summary, "RECOVERED_SUMMARY") {
			t.Fatal("post lost generated summary")
		}
	}})
	a.processMessageWithContext(t.Context(), prompt)
	calls := mock.Calls()
	if before != 1 || after != 1 || len(calls) != 3 {
		t.Fatalf("before=%d after=%d calls=%d", before, after, len(calls))
	}
	if !strings.Contains(calls[1].Message, "RECOVERY_GUIDANCE") {
		t.Fatal("summary lost pre-hook guidance")
	}
	found := false
	for _, message := range calls[2].History {
		for _, part := range message.Parts {
			if part != nil && strings.Contains(part.Text, "RECOVERED_SUMMARY") {
				found = true
			}
		}
	}
	if !found || len(calls[2].History) >= len(calls[0].History) {
		t.Fatal("retry used original overflowing history")
	}
}

func TestContextLimitRetrySendsALargePromptOnce(t *testing.T) {
	prompt := "Update value.py using this specification. " + strings.Repeat("Each record keeps its own checksum. ", 200) + "END_OF_SPEC"
	for _, test := range []struct {
		name     string
		recent   int
		retained bool
	}{{"prompt retained", 4, true}, {"prompt summarized", 1, false}} {
		t.Run(test.name, func(t *testing.T) {
			mock := testkit.NewMockClient().EnqueueScript(testkit.ResponseScript{Chunks: []client.ResponseChunk{
				{FunctionCalls: []*genai.FunctionCall{{ID: "change-1", Name: "edit", Args: map[string]any{"file_path": "value.py", "old_string": "start", "new_string": "end"}}}},
				{Done: true, FinishReason: genai.FinishReasonStop},
			}}).EnqueueError(&client.HTTPError{StatusCode: 400, Message: "prompt is too long"}).
				EnqueueText("Summary of earlier work.").EnqueueText("Complete.")
			edit := &appHeadlessScriptedTool{name: "edit", results: []tools.ToolResult{tools.NewSuccessResult("change-on-disk")}}
			a, _ := newHeadlessPolicyTestApp(t, mock, edit)
			for range 10 {
				a.session.AddUserMessage(strings.Repeat("earlier details ", 30))
				a.session.AddModelMessage("acknowledged")
			}
			a.contextManager = appcontext.NewContextManager(t.Context(), a.session, mock,
				&config.ContextConfig{EnableAutoSummary: true, MaxInputTokens: 100000})
			defer a.contextManager.Close()
			a.contextManager.SetSummaryStrategy(appcontext.SummaryStrategy{
				InitialMessageCount: 2, RecentMessageCount: test.recent, MinMessagesForSummary: 1, MaxHistorySize: 1000,
			})
			result, err := a.RunHeadlessWithOptions(t.Context(), prompt, HeadlessOptions{
				Stdout: io.Discard, Stderr: io.Discard, NoSelfReview: true,
			})
			calls := mock.Calls()
			if err != nil || result.Result != "Complete." || len(calls) != 4 || edit.CallCount() != 1 {
				t.Fatalf("requests=%d edits=%d err=%v", len(calls), edit.CallCount(), err)
			}
			retry := calls[3]
			inHistory := 0
			for _, message := range retry.History {
				for _, part := range message.Parts {
					if strings.Contains(part.Text, prompt) {
						inHistory++
					}
				}
			}
			resent := strings.Contains(retry.Message, prompt)
			if (inHistory == 1) != test.retained || resent == test.retained {
				t.Fatalf("history copies=%d, resent=%v, retained=%v", inHistory, resent, test.retained)
			}
			if !strings.Contains(retry.Message, prompt[:100]) || !strings.Contains(retry.Message, "without repeating") {
				t.Fatalf("retry no longer identifies the request: %s", retry.Message)
			}
		})
	}
}
