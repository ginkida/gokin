package client

import (
	"context"
	"errors"
	"time"
)

type subagentRetryKey struct{}

type subagentRetryScope struct {
	toolID, agentType string
	started           time.Time
}

type SubagentRetry struct {
	AgentID      string `json:"agent_id"`
	Attempt      int    `json:"attempt"`
	MaxRetries   int    `json:"max_retries"`
	RetryDelayMS int64  `json:"retry_delay_ms"`
	ErrorStatus  *int   `json:"error_status"`
	Category     string `json:"error_category"`
}

func ContextWithSubagentRetries(ctx context.Context, toolID, agentType string) context.Context {
	return context.WithValue(ctx, subagentRetryKey{}, subagentRetryScope{toolID, agentType, time.Now()})
}

func withoutSubagentRetries(ctx context.Context) context.Context {
	if ctx.Value(subagentRetryKey{}) == nil {
		return ctx
	}
	return context.WithValue(ctx, subagentRetryKey{}, subagentRetryScope{})
}

// WaitForRetry reports a subagent's actual backoff and clears its indicator
// before the next attempt or before cancellation propagates.
func WaitForRetry(ctx context.Context, lastErr error, attempt, maxRetries int, delay time.Duration) error {
	if err := ContextErr(ctx); err != nil {
		return err
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	scope, _ := ctx.Value(subagentRetryKey{}).(subagentRetryScope)
	observer, _ := ctx.Value(messageObserverKey{}).(messageObserver)
	if scope.toolID != "" && observer.agentID != "" && observer.parentID != "" && observer.observe != nil {
		status, category := subagentRetryError(lastErr)
		event := MessageEvent{Kind: "subagent_progress", ID: scope.toolID, SubagentType: scope.agentType}
		emit := func(retry *SubagentRetry) {
			event.Duration = time.Since(scope.started)
			event.SubagentRetry = retry
			observer.emit(event)
		}
		emit(&SubagentRetry{
			AgentID: observer.agentID, Attempt: attempt, MaxRetries: maxRetries,
			RetryDelayMS: delay.Milliseconds(), ErrorStatus: status, Category: category,
		})
		defer emit(nil)
	}
	select {
	case <-ctx.Done():
		return ContextErr(ctx)
	case <-timer.C:
		return nil
	}
}

func subagentRetryError(err error) (*int, string) {
	var status int
	var api *APIError
	var http *HTTPError
	switch {
	case errors.As(err, &api):
		status = api.StatusCode
	case errors.As(err, &http):
		status = http.StatusCode
	default:
		status, _, _ = ollamaHTTPStatus(err)
	}
	var code *int
	if status > 0 {
		code = &status
	}
	switch {
	case status == 401 || status == 403:
		return code, "authentication_failed"
	case status == 429 || IsRateLimitError(err):
		return code, "rate_limit"
	case status == 529 || IsOverloadError(err):
		return code, "overloaded"
	case status >= 500 && status <= 599:
		return code, "server_error"
	default:
		return code, "unknown"
	}
}
