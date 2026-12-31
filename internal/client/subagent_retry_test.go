package client

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"testing/synctest"
	"time"
)

func TestAnthropicTransportRetryEmitsOneBackoffAndOneClear(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		transport := &retryableFailureRoundTripper{}
		httpClient := &AnthropicClient{
			config: AnthropicConfig{
				Model: "deepseek-v4-pro", BaseURL: "https://api.deepseek.invalid", APIKey: "fixture",
				Provider: "deepseek", MaxRetries: 1, RetryDelay: time.Second, HTTPTimeout: time.Minute,
			},
			httpClient: &http.Client{Transport: transport},
		}
		var events []MessageEvent
		ctx := ContextWithMessageObserver(t.Context(), func(event MessageEvent) { events = append(events, event) })
		ctx = ContextWithMessageParent(ctx, "worker", "launch", "")
		ctx = ContextWithSubagentRetries(ctx, "launch", "general-purpose")
		if _, err := httpClient.SendMessage(ctx, "Transport fixture."); err == nil {
			t.Fatal("expected exhausted transport error")
		}
		if transport.calls != 2 || len(events) != 2 || events[0].SubagentRetry == nil || events[1].SubagentRetry != nil {
			t.Fatalf("transport attempts = %d, events = %+v", transport.calls, events)
		}
		retry := events[0].SubagentRetry
		if retry.Attempt != 1 || retry.MaxRetries != 1 || retry.ErrorStatus != nil || retry.Category != "unknown" {
			t.Fatalf("transport retry = %+v", retry)
		}
	})
}

func TestSubagentRetryCancellationClearsOnlyItsOrigin(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		events := make(chan MessageEvent, 4)
		root := ContextWithMessageObserver(t.Context(), func(event MessageEvent) { events <- event })
		first, cancelFirst := context.WithCancel(ContextWithSubagentRetries(
			ContextWithMessageParent(root, "agent-a", "original-a", ""), "resume-a", "general-purpose"))
		defer cancelFirst()
		second, cancelSecond := context.WithCancel(ContextWithSubagentRetries(
			ContextWithMessageParent(root, "agent-b", "launch-b", ""), "launch-b", "Explore"))
		defer cancelSecond()
		finished := make(chan error, 2)
		delay := time.Minute
		go func() {
			finished <- WaitForRetry(first, &APIError{StatusCode: 429, Message: "rate limit"}, 2, 10, delay)
		}()
		go func() { finished <- WaitForRetry(second, &HTTPError{StatusCode: 529}, 1, 5, delay) }()
		active := map[string]MessageEvent{}
		for range 2 {
			event := <-events
			if event.SubagentRetry == nil {
				t.Fatalf("missing retry metadata: %+v", event)
			}
			active[event.AgentID] = event
		}
		a, b := active["agent-a"], active["agent-b"]
		if a.ParentToolUseID != "original-a" || a.ID != "resume-a" || a.SubagentRetry.Category != "rate_limit" ||
			b.ParentToolUseID != "launch-b" || b.ID != "launch-b" || b.SubagentRetry.Category != "overloaded" {
			t.Fatalf("unexpected active retries: %+v, %+v", a, b)
		}
		cancelFirst()
		cleared := <-events
		if cleared.ParentToolUseID != "original-a" || cleared.SubagentRetry != nil || !errors.Is(<-finished, context.Canceled) {
			t.Fatalf("unexpected cancellation frame: %+v", cleared)
		}
		time.Sleep(delay)
		cleared = <-events
		if cleared.ParentToolUseID != "launch-b" || cleared.SubagentRetry != nil || <-finished != nil {
			t.Fatalf("unexpected completed wait frame: %+v", cleared)
		}
	})
}
