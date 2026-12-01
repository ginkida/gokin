package mcp

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"
)

type modernSubscription struct {
	id              int64
	generation      uint64
	cancel          context.CancelFunc
	acked           bool
	tools           bool
	stopTimer       func() bool
	cancelAttempt   context.CancelFunc
	serverCancelled bool
}

func (c *Client) stopModernSubscription() {
	c.mu.Lock()
	if c.subscription != nil {
		c.subscription.cancel()
		c.subscription = nil
	}
	c.mu.Unlock()
}

func (c *Client) startModernSubscription() {
	c.mu.Lock()
	if c.ctx.Err() != nil || !c.initialized || c.protocolVersion != ModernProtocolVersion || c.notificationHandler == nil || c.subscription != nil {
		c.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(c.ctx)
	subscription := &modernSubscription{cancel: cancel, generation: c.generation.Load()}
	c.subscription = subscription
	c.notifWg.Add(1)
	c.mu.Unlock()
	go func() {
		defer c.notifWg.Done()
		defer cancel()
		defer func() {
			c.mu.Lock()
			if c.subscription == subscription {
				c.subscription = nil
			}
			c.mu.Unlock()
		}()
		for ctx.Err() == nil {
			unsupported := c.listenModernOnce(ctx, subscription)
			if unsupported {
				return
			}
			timer := time.NewTimer(time.Second)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
	}()
}

func (c *Client) listenModernOnce(parent context.Context, subscription *modernSubscription) bool {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	budget := newRPCBudget(ctx, 0) // the stream lifetime is not a tool-processing timeout
	defer budget.close()
	id := atomic.AddInt64(&c.nextID, 1)
	response := make(chan *JSONRPCMessage, 1)
	c.pendingMu.Lock()
	c.pending[id] = response
	c.pendingMu.Unlock()
	defer func() { c.pendingMu.Lock(); delete(c.pending, id); c.pendingMu.Unlock() }()
	c.mu.Lock()
	if c.subscription != subscription || c.generation.Load() != subscription.generation {
		c.mu.Unlock()
		return true
	}
	subscription.id, subscription.acked, subscription.tools = id, false, false
	subscription.cancelAttempt, subscription.serverCancelled = cancel, false
	transport := c.transport
	timeout := c.config.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	timer := time.AfterFunc(timeout, cancel)
	subscription.stopTimer = timer.Stop
	c.mu.Unlock()
	defer timer.Stop()
	notifyCancelled := func() {
		c.mu.RLock()
		peerCancelled := subscription.serverCancelled
		c.mu.RUnlock()
		if !peerCancelled && c.config.Transport == "stdio" && c.ctx.Err() == nil && c.generation.Load() == subscription.generation && c.config.CheckReady(c.ctx) == nil {
			notifyCtx, stop := context.WithTimeout(c.ctx, 300*time.Millisecond)
			defer stop()
			_ = sendOn(notifyCtx, transport, &JSONRPCMessage{Method: "notifications/cancelled", Params: map[string]any{"requestId": id}})
		}
	}
	params, err := c.modernParams(ctx, MethodSubscriptionsListen, map[string]any{"notifications": map[string]any{"toolsListChanged": true}})
	if err != nil || c.config.CheckReady(ctx) != nil {
		return true
	}
	err = sendOn(budget, transport, &JSONRPCMessage{ID: id, Method: MethodSubscriptionsListen, Params: params})
	if ctx.Err() != nil {
		notifyCancelled()
		return false
	}
	if err != nil {
		var rpcError *Error
		if errors.As(err, &rpcError) {
			return rpcError.Code == ErrCodeMethodNotFound || rpcError.Code == ErrCodeInvalidParams
		}
		return false
	}
	select {
	case <-ctx.Done():
		notifyCancelled()
		return false
	case result := <-response:
		if result.Error != nil {
			return result.Error.Code == ErrCodeMethodNotFound || result.Error.Code == ErrCodeInvalidParams
		}
		// A final response closes the subscription. A new request subscribes again.
		return false
	}
}

// Change notifications are accepted only for the active, acknowledged filter.
// A stream's old ID cannot refresh the current registry after reconnect.
func (c *Client) acceptModernNotification(message *JSONRPCMessage) bool {
	if message.Method == "notifications/cancelled" {
		// Modern stdio servers may terminate only a subscriptions/listen
		// request. They cannot cancel another call or another operation's UI.
		if c.config.Transport != "stdio" {
			return false
		}
		params, _ := message.Params.(map[string]any)
		key, valid := rpcIDKey(params["requestId"])
		c.mu.Lock()
		defer c.mu.Unlock()
		if sub := c.subscription; valid && sub != nil && sub.id > 0 && sub.generation == c.generation.Load() && key == fmt.Sprintf("n:%d", sub.id) && sub.cancelAttempt != nil {
			sub.serverCancelled = true
			sub.cancelAttempt()
		}
		return false
	}
	if params, ok := message.Params.(map[string]any); ok {
		if meta, ok := params["_meta"].(map[string]any); ok && meta[metaSubscriptionID] != nil {
			if message.Method != "notifications/subscriptions/acknowledged" && message.Method != "notifications/tools/list_changed" {
				return false
			}
		}
	}
	switch message.Method {
	case "notifications/subscriptions/acknowledged", "notifications/tools/list_changed", "notifications/prompts/list_changed", "notifications/resources/list_changed", "notifications/resources/updated":
		params, ok := message.Params.(map[string]any)
		if !ok {
			return false
		}
		meta, _ := params["_meta"].(map[string]any)
		key, valid := rpcIDKey(meta[metaSubscriptionID])
		c.mu.Lock()
		defer c.mu.Unlock()
		sub := c.subscription
		if !valid || sub == nil || sub.id <= 0 || sub.generation != c.generation.Load() || key != fmt.Sprintf("n:%d", sub.id) {
			return false
		}
		if message.Method == "notifications/subscriptions/acknowledged" {
			if sub.acked {
				return false
			}
			filter, ok := params["notifications"].(map[string]any)
			if !ok {
				sub.cancel()
				return false
			}
			sub.acked = true
			sub.tools, _ = filter["toolsListChanged"].(bool)
			if sub.stopTimer != nil {
				sub.stopTimer()
			}
			return false
		}
		return sub.acked && sub.tools && message.Method == "notifications/tools/list_changed"
	case "notifications/elicitation/complete":
		return false // legacy-only server notifications
	default:
		return true
	}
}
