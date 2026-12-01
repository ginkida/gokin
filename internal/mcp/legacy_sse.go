package mcp

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// SSETransport supports the original two-endpoint HTTP+SSE protocol. It keeps
// the server's GET stream alive while sending requests to its endpoint event.
type SSETransport struct {
	*HTTPTransport
	startOnce sync.Once
	ready     chan struct{}
	endpoint  string // HTTPTransport.mu
	streamErr error  // HTTPTransport.mu
}

func NewSSETransport(ctx context.Context, address string, headers map[string]string, timeout time.Duration) (*SSETransport, error) {
	transport, err := NewHTTPTransport(ctx, address, headers, timeout)
	if err != nil {
		return nil, err
	}
	return &SSETransport{HTTPTransport: transport, ready: make(chan struct{})}, nil
}

func (t *SSETransport) Send(message *JSONRPCMessage) error {
	return t.SendContext(t.ctx, message)
}

func (t *SSETransport) SendContext(ctx context.Context, message *JSONRPCMessage) error {
	t.startOnce.Do(func() {
		t.mu.Lock()
		defer t.mu.Unlock()
		if t.closed {
			return
		}
		t.notificationsDone = make(chan struct{})
		go t.receiveLegacyStream()
	})
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.ctx.Done():
		return t.ctx.Err()
	case <-t.ready:
	}
	t.mu.Lock()
	endpoint, err := t.endpoint, t.streamErr
	t.mu.Unlock()
	if err != nil {
		return err
	}
	return t.sendToContext(ctx, message, endpoint)
}

func (t *SSETransport) receiveLegacyStream() {
	defer close(t.notificationsDone)
	ready := false
	var streamErr error
	defer func() {
		if streamErr == nil {
			streamErr = fmt.Errorf("MCP legacy SSE stream ended")
		}
		t.mu.Lock()
		t.streamErr = streamErr
		t.mu.Unlock()
		if !ready {
			close(t.ready)
		}
		select {
		case t.errChan <- streamErr:
		case <-t.ctx.Done():
		}
	}()
	ctx, cancel := context.WithCancel(t.ctx)
	defer cancel()
	// Header arrival alone does not finish bootstrap: the endpoint event must
	// also arrive within the connection timeout.
	timeoutDone := make(chan struct{})
	timer := time.AfterFunc(t.timeout, func() { cancel(); close(timeoutDone) })
	stopBootstrap := sync.OnceFunc(func() {
		if !timer.Stop() {
			<-timeoutDone
		}
	})
	defer stopBootstrap()
	req, err := t.streamRequest(ctx, "")
	if err != nil {
		streamErr = err
		return
	}
	client := *t.client
	client.Timeout = 0
	resp, err := client.Do(req)
	if err != nil {
		streamErr = sanitizeHTTPError(err)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream") {
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			streamErr = &AuthRequiredError{Status: resp.StatusCode}
		} else {
			streamErr = fmt.Errorf("MCP legacy SSE endpoint rejected (HTTP %d)", resp.StatusCode)
		}
		return
	}
	decoder := newSSEDecoder(resp.Body)
	for {
		event, err := decoder.Next()
		if err != nil {
			streamErr = err
			return
		}
		if event.Type == "endpoint" {
			if ready {
				streamErr = fmt.Errorf("MCP legacy SSE endpoint changed during a session")
				return
			}
			endpoint, err := legacyEndpoint(t.url, string(event.Data))
			if err != nil {
				streamErr = err
				return
			}
			stopBootstrap()
			if err := ctx.Err(); err != nil {
				streamErr = err
				return
			}
			t.mu.Lock()
			t.endpoint = endpoint
			t.mu.Unlock()
			ready = true
			close(t.ready)
			continue
		}
		if len(event.Data) == 0 {
			continue
		}
		if !ready {
			streamErr = fmt.Errorf("MCP legacy SSE message arrived before its endpoint")
			return
		}
		var message JSONRPCMessage
		if err := decodeRPC(event.Data, &message); err != nil {
			streamErr = fmt.Errorf("invalid MCP legacy SSE message: %w", err)
			return
		}
		if err := t.enqueueHTTPResponses([]*JSONRPCMessage{&message}); err != nil {
			streamErr = err
			return
		}
	}
}

func legacyEndpoint(address, reference string) (string, error) {
	if strings.TrimSpace(reference) == "" {
		return "", fmt.Errorf("MCP SSE endpoint is empty")
	}
	if len(reference) > 32<<10 {
		return "", fmt.Errorf("MCP SSE endpoint exceeds length limit")
	}
	base, err := url.Parse(address)
	if err != nil {
		return "", fmt.Errorf("invalid MCP SSE origin")
	}
	ref, err := url.Parse(reference)
	if err != nil {
		return "", fmt.Errorf("invalid MCP SSE endpoint")
	}
	endpoint := base.ResolveReference(ref)
	if endpoint.User != nil || endpoint.Fragment != "" || endpoint.Scheme != base.Scheme || !strings.EqualFold(endpoint.Host, base.Host) || endpoint.Host == "" {
		return "", fmt.Errorf("MCP SSE endpoint changed origin; refusing to forward credentials")
	}
	return endpoint.String(), nil
}
