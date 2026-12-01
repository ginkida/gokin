package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"strconv"
	"strings"
	"time"

	"gokin/internal/hooks"
	"gokin/internal/tools"
)

type incomingRequest struct {
	cancel     context.CancelFunc
	generation uint64
	budget     *rpcBudget
	responding bool // incomingMu; ID may be reused once a response starts
}

func canElicitDuring(ctx context.Context, method string) bool {
	return !tools.IsHeadlessInvocation(ctx) && !hooks.AgentHookActive(ctx) && hooks.RuntimeInfoFromContext(ctx).AgentID == "" && (method == MethodToolsCall || method == MethodResourcesRead || method == MethodPromptsGet)
}

func rpcIDKey(id any) (string, bool) {
	if value, ok := id.(string); ok {
		return "s:" + value, len(value) <= 4096
	}
	var raw string
	switch value := id.(type) {
	case json.Number:
		raw = string(value)
	case float64:
		raw = strconv.FormatFloat(value, 'g', -1, 64)
	case int:
		raw = strconv.Itoa(value)
	case int64:
		raw = strconv.FormatInt(value, 10)
	default:
		return "", false
	}
	if len(raw) > 128 {
		return "", false
	}
	// Bound exponent expansion before big.Rat parses it. A short JSON number
	// such as 1e999999999 must not allocate a correspondingly huge integer.
	if index := strings.IndexAny(raw, "eE"); index >= 0 {
		exponent, err := strconv.Atoi(raw[index+1:])
		if err != nil || exponent < -128 || exponent > 128 {
			return "", false
		}
	}
	value, ok := new(big.Rat).SetString(raw)
	if !ok || !value.IsInt() {
		return "", false
	}
	return "n:" + value.Num().String(), true
}

func sendOn(ctx context.Context, transport Transport, msg *JSONRPCMessage) error {
	if sender, ok := transport.(interface {
		SendContext(context.Context, *JSONRPCMessage) error
	}); ok {
		return sender.SendContext(ctx, msg)
	}
	return transport.Send(msg)
}

func (c *Client) clientCapabilities() map[string]any {
	c.mu.RLock()
	handler := c.elicitationHandler
	c.mu.RUnlock()
	result := map[string]any{}
	if handler != nil {
		result["elicitation"] = map[string]any{"form": map[string]any{}, "url": map[string]any{}}
	}
	return result
}

func (c *Client) SetElicitationHandler(handler ElicitationHandler) {
	c.mu.Lock()
	c.elicitationHandler = handler
	c.mu.Unlock()
}

func (c *Client) cancelIncoming(id any) {
	key, ok := rpcIDKey(id)
	if !ok {
		return
	}
	c.incomingMu.Lock()
	request := c.incoming[key]
	c.incomingMu.Unlock()
	if request != nil {
		request.cancel()
	}
}

func (c *Client) cancelServerRequests() {
	c.stopModernSubscription()
	c.incomingMu.Lock()
	defer c.incomingMu.Unlock()
	c.generation.Add(1)
	for _, request := range c.incoming {
		request.cancel()
	}
	for _, cancel := range c.modernInputs {
		cancel()
	}
	c.urlElicitations = nil
}

func (c *Client) cancelRequestsForBudget(budget *rpcBudget) {
	c.incomingMu.Lock()
	defer c.incomingMu.Unlock()
	for _, request := range c.incoming {
		if request.budget == budget {
			request.cancel()
		}
	}
}

func (c *Client) handleServerRequest(msg *JSONRPCMessage, transport Transport) {
	key, valid := rpcIDKey(msg.ID)
	if c.ctx.Err() != nil {
		return
	}
	c.incomingMu.Lock()
	previous := c.incoming[key]
	if !valid || len(msg.Method) > 256 || previous != nil && !previous.responding || c.incomingActive >= 16 {
		c.incomingMu.Unlock()
		// A duplicated ID cannot be answered unambiguously, and an unbounded
		// reject queue would itself be a resource exhaustion vector.
		c.cancel()
		c.cancelServerRequests()
		_ = transport.Close()
		return
	}
	parent := c.ctx
	budget := msg.budget
	if budget == nil {
		c.pendingMu.Lock()
		// Stdio/legacy SSE lack stream-local correlation. Only attribute a
		// request when exactly one user operation owns the conversation.
		if len(c.pendingBudgets) == 1 {
			for _, active := range c.pendingBudgets {
				budget = active
			}
		}
		c.pendingMu.Unlock()
	}
	if budget != nil {
		parent = budget
	}
	ctx, cancel := context.WithTimeout(parent, 5*time.Minute)
	request := &incomingRequest{cancel: cancel, generation: c.generation.Load(), budget: budget}
	if c.incoming == nil {
		c.incoming = make(map[string]*incomingRequest)
	}
	c.incoming[key] = request
	c.incomingActive++
	c.incomingMu.Unlock()
	resume := func() {}
	if msg.Method == "elicitation/create" && budget != nil && budget.canElicit {
		resume = budget.pause()
	}
	c.notifWg.Add(1)
	go func() {
		defer c.notifWg.Done()
		defer resume()
		defer cancel()
		defer func() {
			c.incomingMu.Lock()
			c.incomingActive--
			if c.incoming[key] == request {
				delete(c.incoming, key)
			}
			c.incomingMu.Unlock()
		}()
		response := &JSONRPCMessage{ID: msg.ID}
		acceptedURL := ""
		defer func() {
			if recover() != nil {
				response.Result = nil
				response.Error = &Error{Code: ErrCodeInternalError, Message: "MCP client request handler failed"}
			}
			if c.ctx.Err() != nil || request.generation != c.generation.Load() {
				return
			}
			if err := c.config.CheckReady(c.ctx); err != nil {
				return
			}
			base := c.ctx
			if msg.Method == "elicitation/create" && response.Error == nil {
				if ctx.Err() != nil {
					response.Result = &ElicitationResult{Action: "cancel"}
					acceptedURL = ""
				} else {
					base = ctx
				}
			}
			if acceptedURL != "" {
				c.trackURLElicitation(acceptedURL, request.generation)
			}
			// Release the ID before handing bytes to the transport: the server
			// can receive a response and reuse its ID before Send returns.
			// incomingActive still bounds goroutines blocked in response I/O.
			c.incomingMu.Lock()
			request.responding = true
			c.incomingMu.Unlock()
			replyCtx, stop := context.WithTimeout(base, 5*time.Second)
			defer stop()
			if err := sendOn(replyCtx, transport, response); err != nil && acceptedURL != "" {
				c.completeURLElicitation(map[string]any{"elicitationId": acceptedURL})
			}
		}()
		switch msg.Method {
		case MethodPing:
			response.Result = map[string]any{}
		case "elicitation/create":
			c.mu.RLock()
			handler := c.elicitationHandler
			initialized := c.initialized
			c.mu.RUnlock()
			if handler == nil || !initialized || budget == nil || !budget.canElicit || budget.Err() != nil {
				response.Error = &Error{Code: ErrCodeInvalidParams, Message: "Elicitation is unavailable in this client session"}
				return
			}
			if err := c.config.CheckReady(ctx); err != nil {
				response.Result = &ElicitationResult{Action: "cancel"}
				return
			}
			params, err := ParseElicitation(msg.Params)
			if err != nil {
				response.Error = &Error{Code: ErrCodeInvalidParams, Message: err.Error()}
				return
			}
			result, err := handler(ctx, c.serverName, params)
			if err != nil || ctx.Err() != nil {
				response.Result = &ElicitationResult{Action: "cancel"}
				return
			}
			if err := params.ValidateResult(result); err != nil {
				response.Error = &Error{Code: ErrCodeInvalidParams, Message: "Invalid elicitation response"}
				return
			}
			if params.Mode == "url" && result.Action == "accept" {
				acceptedURL = params.ElicitationID
			}
			response.Result = result
		default:
			response.Error = &Error{Code: ErrCodeMethodNotFound, Message: fmt.Sprintf("Unsupported MCP client method %q", msg.Method)}
		}
	}()
}

// Completion receipts are advisory and only valid for URLs the user accepted
// in this connection generation. Bound storage even for long-lived servers.
func (c *Client) trackURLElicitation(id string, generation uint64) {
	c.incomingMu.Lock()
	defer c.incomingMu.Unlock()
	if c.ctx.Err() != nil || c.generation.Load() != generation {
		return
	}
	if c.urlElicitations == nil {
		c.urlElicitations = make(map[string]time.Time)
	}
	if len(c.urlElicitations) >= 64 {
		var oldest string
		var timestamp time.Time
		for key, at := range c.urlElicitations {
			if timestamp.IsZero() || at.Before(timestamp) {
				oldest, timestamp = key, at
			}
		}
		delete(c.urlElicitations, oldest)
	}
	c.urlElicitations[id] = time.Now()
}

func (c *Client) completeURLElicitation(params any) bool {
	object, ok := params.(map[string]any)
	if !ok {
		return false
	}
	id, ok := object["elicitationId"].(string)
	if !ok {
		return false
	}
	c.incomingMu.Lock()
	defer c.incomingMu.Unlock()
	_, exists := c.urlElicitations[id]
	delete(c.urlElicitations, id)
	return exists
}

// URL-required errors do not authorize replaying a possibly mutating tool.
// Ask the human directly and return an explicit manual-retry outcome.
func (c *Client) handleURLElicitationRequired(ctx context.Context, rpcError *Error) (resultErr error) {
	defer func() {
		if recover() != nil {
			resultErr = fmt.Errorf("MCP URL interaction handler failed")
		}
	}()
	c.mu.RLock()
	handler := c.elicitationHandler
	c.mu.RUnlock()
	data, ok := rpcError.Data.(map[string]any)
	if !ok || handler == nil {
		return fmt.Errorf("MCP server requires URL interaction; an interactive elicitation handler is unavailable")
	}
	entries, ok := data["elicitations"].([]any)
	if !ok || len(entries) == 0 || len(entries) > 8 {
		return fmt.Errorf("invalid MCP URL interaction request")
	}
	requests := make([]*ElicitationRequest, 0, len(entries))
	for _, entry := range entries {
		request, err := ParseElicitation(entry)
		if err != nil || request.Mode != "url" {
			return fmt.Errorf("invalid MCP URL interaction request")
		}
		requests = append(requests, request)
	}
	resume := rpcBudgetFrom(ctx).pause()
	defer resume()
	generation := c.generation.Load()
	for _, request := range requests {
		if ctx.Err() != nil || c.ctx.Err() != nil || generation != c.generation.Load() || c.config.CheckReady(ctx) != nil {
			return fmt.Errorf("MCP URL interaction cancelled")
		}
		result, err := handler(ctx, c.serverName, request)
		if err != nil || ctx.Err() != nil || c.ctx.Err() != nil || generation != c.generation.Load() || c.config.CheckReady(ctx) != nil || request.ValidateResult(result) != nil || result.Action != "accept" {
			return fmt.Errorf("MCP URL interaction declined or cancelled")
		}
		c.trackURLElicitation(request.ElicitationID, generation)
	}
	return fmt.Errorf("MCP server requested browser interaction. Complete it, then explicitly retry the operation; the original call has not been repeated")
}
