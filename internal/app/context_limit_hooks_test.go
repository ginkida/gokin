package app

import (
	"context"
	"errors"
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
