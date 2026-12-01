package mcp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"gokin/internal/logging"
)

func (t *HTTPTransport) SetProtocolVersion(version string) {
	t.mu.Lock()
	t.protocolVersion = version
	if version == ModernProtocolVersion {
		t.sessionID = ""
	}
	t.mu.Unlock()
}

// The optional GET stream belongs to the transport, not the initialize call.
// POST request deadlines must not terminate unsolicited server notifications.
func (t *HTTPTransport) startNotifications() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed || t.notificationsStarted || t.protocolVersion == ModernProtocolVersion {
		return
	}
	t.notificationsStarted = true
	t.notificationsDone = make(chan struct{})
	go func() {
		defer close(t.notificationsDone)
		lastID := ""
		retry := time.Second
		failures := 0
		for t.ctx.Err() == nil {
			unsupported, err := t.receiveNotifications(&lastID, &retry)
			if unsupported || t.ctx.Err() != nil {
				return
			}
			// A zero retry is legal; a small floor avoids a busy reconnect loop.
			delay := max(retry, 100*time.Millisecond)
			if err != nil {
				logging.Debug("MCP notification stream disconnected", "origin", httpOrigin(t.url), "error", sanitizeHTTPError(err))
				// The stream is optional: a server that keeps failing it must
				// not be polled once a second for the life of the connection.
				failures++
				delay = min(max(retry, time.Second)<<min(failures, 6), time.Minute)
			} else {
				failures = 0
			}
			timer := time.NewTimer(delay)
			select {
			case <-timer.C:
			case <-t.ctx.Done():
				timer.Stop()
				return
			}
		}
	}()
}

func (t *HTTPTransport) receiveNotifications(lastID *string, retry *time.Duration) (bool, error) {
	ctx, cancel := context.WithCancel(t.ctx)
	defer cancel()
	req, err := t.streamRequest(ctx, *lastID)
	if err != nil {
		return false, sanitizeHTTPError(err)
	}

	// Bound connection/header setup, but allow an established stream to remain
	// idle indefinitely. Its body is still cancelled on transport shutdown.
	client := *t.client
	client.Timeout = 0
	headerTimer := time.AfterFunc(t.timeout, cancel)
	resp, err := client.Do(req)
	headerTimer.Stop()
	if err != nil {
		return false, sanitizeHTTPError(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 && resp.StatusCode < 500 &&
		resp.StatusCode != http.StatusRequestTimeout && resp.StatusCode != http.StatusTooManyRequests {
		// GET streams are optional in Streamable HTTP. 405 is the documented
		// refusal, but servers also answer 400/401/403/404; none of those will
		// change on retry, and real requests still report auth problems.
		return true, nil
	}
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("MCP notification stream returned HTTP %d", resp.StatusCode)
	}
	if !strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream") {
		return true, fmt.Errorf("MCP notification endpoint did not return an SSE stream")
	}
	decoder := newSSEDecoder(resp.Body)
	for {
		event, err := decoder.Next()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return false, nil
			}
			return false, err
		}
		if event.HasRetry {
			*retry = event.Retry
		}
		if len(event.Data) > 0 {
			var message JSONRPCMessage
			if err := decodeRPC(event.Data, &message); err != nil {
				return false, fmt.Errorf("invalid MCP notification event: %w", err)
			}
			if err := t.enqueueHTTPResponses([]*JSONRPCMessage{&message}); err != nil {
				return false, err
			}
		}
		// Advance only after delivery, so a reconnect can replay a refused event.
		if event.HasID {
			*lastID = event.ID
		}
	}
}

func (t *HTTPTransport) streamRequest(ctx context.Context, lastID string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, t.url, nil)
	if err != nil {
		return nil, sanitizeHTTPError(err)
	}
	for k, v := range t.headers {
		req.Header.Set(k, v)
	}
	if err := t.applyOAuth(ctx, req); err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "text/event-stream")
	t.mu.Lock()
	sid, version := t.sessionID, t.protocolVersion
	t.mu.Unlock()
	if sid != "" {
		req.Header.Set("Mcp-Session-Id", sid)
	}
	if version != "" {
		req.Header.Set("Mcp-Protocol-Version", version)
	}
	if lastID != "" {
		req.Header.Set("Last-Event-ID", lastID)
	}
	return req, nil
}

// Resume only the response stream. Replaying the original POST could execute a
// mutating tools/call twice after a connection drop.
func (t *HTTPTransport) resumePOSTStream(ctx context.Context, lastID, pendingSessionID string, retry time.Duration) (*http.Response, error) {
	timer := time.NewTimer(max(retry, 100*time.Millisecond))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-timer.C:
	}
	req, err := t.streamRequest(ctx, lastID)
	if err != nil {
		return nil, err
	}
	if pendingSessionID != "" {
		req.Header.Set("Mcp-Session-Id", pendingSessionID)
	}
	resp, err := t.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("MCP SSE resume failed: %w", sanitizeHTTPError(err))
	}
	if resp.StatusCode != http.StatusOK || !strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream") {
		resp.Body.Close()
		return nil, fmt.Errorf("MCP SSE resume rejected (HTTP %d)", resp.StatusCode)
	}
	return resp, nil
}
