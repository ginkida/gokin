package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"
)

const (
	metaProtocolVersion    = "io.modelcontextprotocol/protocolVersion"
	metaClientInfo         = "io.modelcontextprotocol/clientInfo"
	metaClientCapabilities = "io.modelcontextprotocol/clientCapabilities"
	metaServerInfo         = "io.modelcontextprotocol/serverInfo"
	metaSubscriptionID     = "io.modelcontextprotocol/subscriptionId"
)

func (c *Client) isModern() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.protocolVersion == ModernProtocolVersion
}

func jsonObject(value any) (map[string]any, error) {
	if value == nil {
		return map[string]any{}, nil
	}
	data, err := json.Marshal(value)
	if err != nil {
		return nil, fmt.Errorf("invalid MCP object")
	}
	var object map[string]any
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if decoder.Decode(&object) != nil || object == nil {
		return nil, fmt.Errorf("expected MCP object")
	}
	return object, nil
}

func (c *Client) modernParams(ctx context.Context, method string, params any) (map[string]any, error) {
	object, err := jsonObject(params)
	if err != nil {
		return nil, err
	}
	metadata, _ := object["_meta"].(map[string]any)
	if metadata == nil {
		metadata = map[string]any{}
	}
	metadata[metaProtocolVersion] = ModernProtocolVersion
	metadata[metaClientInfo] = &ClientInfo{Name: "gokin", Version: "1.0.0"}
	capabilities := map[string]any{}
	if canElicitDuring(ctx, method) {
		capabilities = c.clientCapabilities()
	}
	if taskCapabilityEnabled(ctx) {
		capabilities["extensions"] = map[string]any{tasksExtension: map[string]any{}}
	}
	metadata[metaClientCapabilities] = capabilities
	object["_meta"] = metadata
	return object, nil
}

type rpcExchange func(context.Context, string, any) (*JSONRPCMessage, error)

var errLegacyDiscoveryResponse = errors.New("MCP discovery received a legacy acknowledgement")
var errModernInputBusy = errors.New("too many concurrent MCP input operations")

// Probe only a read-only, era-unambiguous method. A recognized modern error
// must never cause an initialize downgrade or replay a mutating operation.
func (c *Client) discoverModern(ctx context.Context, exchange rpcExchange, probe bool) (bool, error) {
	if c.forceLegacy || c.config.Transport != "stdio" && c.config.Transport != "http" {
		return false, nil
	}
	params, err := c.modernParams(ctx, MethodDiscover, nil)
	if err != nil {
		return false, err
	}
	probeCtx := ctx
	if probe {
		// The first reply includes process startup or HTTP connection setup.
		// Reserve half of an outer handshake deadline for legacy fallback.
		duration := c.config.Timeout
		if duration <= 0 {
			duration = 30 * time.Second
		}
		if deadline, ok := ctx.Deadline(); ok {
			remaining := time.Until(deadline)
			if remaining <= 0 {
				return false, context.DeadlineExceeded
			}
			if reserve := remaining / 2; reserve < duration {
				duration = reserve
			}
		}
		var cancel context.CancelFunc
		probeCtx, cancel = context.WithTimeout(ctx, duration)
		defer cancel()
	}
	response, err := exchange(probeCtx, MethodDiscover, params)
	if err != nil {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		var rpcError *Error
		if errors.As(err, &rpcError) && (rpcError.Code == -32020 || rpcError.Code == -32021 || rpcError.Code == -32022) {
			return true, fmt.Errorf("modern MCP discovery rejected (RPC %d); no compatible modern version/capabilities were accepted", rpcError.Code)
		}
		if !probe {
			return true, err
		}
		if errors.Is(err, errLegacyDiscoveryResponse) || errors.Is(err, context.DeadlineExceeded) {
			return false, nil
		}
		if c.config.Transport == "stdio" {
			return false, nil
		}
		var status *HTTPStatusError
		if errors.As(err, &status) {
			if status.Status >= 400 && status.Status < 600 {
				return false, nil
			}
			return false, err
		}
		if rpcError != nil {
			return false, nil
		}
		return false, err
	}
	result, err := jsonObject(response.Result)
	if err != nil {
		return true, err
	}
	versions, exists := result["supportedVersions"]
	if !exists {
		if probe {
			return false, nil
		} // legacy server answered an unknown method
		return true, fmt.Errorf("MCP discovery result lacks supportedVersions")
	}
	supported := false
	if list, ok := versions.([]any); ok {
		for _, version := range list {
			if version == ModernProtocolVersion {
				supported = true
			}
		}
	}
	if !supported {
		return true, fmt.Errorf("MCP server has no mutually supported modern protocol version")
	}
	if kind, ok := result["resultType"]; ok && kind != "complete" {
		return true, fmt.Errorf("invalid MCP discovery result type")
	}
	info := &ServerInfo{Name: c.serverName}
	if metadata, ok := result["_meta"].(map[string]any); ok {
		if entry, ok := metadata[metaServerInfo].(map[string]any); ok {
			if name, ok := entry["name"].(string); ok && name != "" {
				info.Name = name
			}
			info.Version, _ = entry["version"].(string)
		}
	}
	caps, ok := result["capabilities"].(map[string]any)
	if !ok {
		return true, fmt.Errorf("MCP discovery lacks valid capabilities")
	}
	data, _ := json.Marshal(caps)
	if json.Unmarshal(data, &info.Capabilities) != nil {
		return true, fmt.Errorf("invalid MCP server capabilities")
	}
	c.mu.Lock()
	if ctx.Err() != nil {
		c.mu.Unlock()
		return true, ctx.Err()
	}
	if c.ctx.Err() != nil {
		c.mu.Unlock()
		return true, c.ctx.Err()
	}
	c.protocolVersion = ModernProtocolVersion
	c.serverInfo = info
	c.initialized = true
	transport := c.transport
	c.mu.Unlock()
	if setter, ok := transport.(interface{ SetProtocolVersion(string) }); ok {
		setter.SetProtocolVersion(ModernProtocolVersion)
	}
	c.startModernSubscription()
	return true, nil
}

func (c *Client) request(ctx context.Context, method string, params any) (*JSONRPCMessage, error) {
	if !c.isModern() || method == MethodInitialize || method == MethodDiscover {
		return c.requestOnce(ctx, method, params)
	}
	timeout := c.config.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	budget := newRPCBudget(ctx, timeout)
	budget.canElicit = canElicitDuring(ctx, method)
	defer budget.close()
	stop := context.AfterFunc(c.ctx, func() { budget.cancel(context.Canceled) })
	defer stop()
	base, err := c.modernParams(budget, method, params)
	if err != nil {
		return nil, err
	}
	current := base
	generation := c.generation.Load()
	abandoned := false
	for round := 0; round < 16; round++ {
		if err := budget.Err(); err != nil {
			return nil, err
		}
		if c.generation.Load() != generation {
			return nil, fmt.Errorf("MCP connection changed during continuation")
		}
		response, err := c.requestOnce(budget, method, current)
		if err != nil {
			return nil, err
		}
		result, err := jsonObject(response.Result)
		if err != nil {
			return nil, err
		}
		kind, present := result["resultType"]
		if !present || kind == "complete" {
			return response, nil
		}
		if kind == "task" && method == MethodToolsCall && taskCapabilityEnabled(ctx) {
			return response, nil
		}
		if kind == "task" {
			return nil, fmt.Errorf("MCP server returned an unnegotiated task; remote work may have started; do not repeat the original operation")
		}
		if kind != "input_required" {
			return nil, fmt.Errorf("unsupported MCP result type")
		}
		if abandoned {
			return nil, fmt.Errorf("MCP interaction was declined or cancelled")
		}
		if method != MethodToolsCall && method != MethodResourcesRead && method != MethodPromptsGet {
			return nil, fmt.Errorf("MCP input requested on an unsupported method")
		}
		if round == 15 {
			return nil, fmt.Errorf("MCP continuation exceeded 16 rounds")
		}
		next, err := c.fulfillModernInput(budget, base, result, generation)
		if err != nil {
			return nil, err
		}
		current = next
		if answers, ok := next["inputResponses"].(map[string]any); ok {
			for _, value := range answers {
				if answer, ok := value.(*ElicitationResult); ok && answer.Action != "accept" {
					abandoned = true
				}
			}
		}
	}
	return nil, fmt.Errorf("MCP continuation exceeded 16 rounds")
}

func (c *Client) fulfillModernInput(ctx context.Context, original, result map[string]any, generation uint64) (next map[string]any, resultErr error) {
	defer func() {
		if recover() != nil {
			next = nil
			resultErr = fmt.Errorf("MCP input handler failed")
		}
	}()
	next, err := jsonObject(original)
	if err != nil {
		return nil, err
	}
	delete(next, "requestState")
	delete(next, "inputResponses")
	state, hasState := result["requestState"]
	if hasState {
		text, ok := state.(string)
		if !ok || len(text) > 256<<10 {
			return nil, fmt.Errorf("invalid MCP continuation state")
		}
		next["requestState"] = text // opaque; never parse, log, or persist
	}
	entries, hasInputs := result["inputRequests"]
	if !hasState && !hasInputs {
		return nil, fmt.Errorf("MCP input result lacks requests and state")
	}
	if !hasInputs {
		return next, nil
	}
	inputs, ok := entries.(map[string]any)
	if !ok || len(inputs) > 16 {
		return nil, fmt.Errorf("invalid or excessive MCP input requests")
	}
	requests := map[string]*ElicitationRequest{}
	var names []string
	// Validate the entire batch before asking the user or sharing any answers.
	for key, input := range inputs {
		object, ok := input.(map[string]any)
		if !ok || len(key) == 0 || len(key) > 4096 || object["method"] != "elicitation/create" {
			return nil, fmt.Errorf("MCP server requested an undeclared client capability")
		}
		request, err := parseElicitation(object["params"], false)
		if err != nil {
			return nil, err
		}
		request.BackgroundTaskID, _ = ctx.Value(taskInputContextKey{}).(string)
		requests[key] = request
		names = append(names, key)
	}
	c.mu.RLock()
	handler := c.elicitationHandler
	c.mu.RUnlock()
	if len(inputs) > 0 && (!rpcBudgetFrom(ctx).canElicit || handler == nil) {
		return nil, fmt.Errorf("MCP elicitation is unavailable for this operation")
	}
	resume := rpcBudgetFrom(ctx).pause()
	defer resume()
	inputCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	budget := rpcBudgetFrom(ctx)
	c.incomingMu.Lock()
	if c.modernInputs == nil {
		c.modernInputs = map[*rpcBudget]context.CancelFunc{}
	}
	if len(c.modernInputs) >= 16 {
		c.incomingMu.Unlock()
		return nil, errModernInputBusy
	}
	c.modernInputs[budget] = cancel
	c.incomingMu.Unlock()
	defer func() { c.incomingMu.Lock(); delete(c.modernInputs, budget); c.incomingMu.Unlock() }()
	answers := map[string]any{}
	abandoned := false
	sort.Strings(names)
	for _, key := range names {
		if abandoned {
			answers[key] = &ElicitationResult{Action: "cancel"}
			continue
		}
		if inputCtx.Err() != nil {
			return nil, inputCtx.Err()
		}
		if err := c.config.CheckReady(inputCtx); err != nil {
			return nil, err
		}
		if c.ctx.Err() != nil || c.generation.Load() != generation {
			return nil, fmt.Errorf("MCP input cancelled or authority changed")
		}
		answer, err := handler(inputCtx, c.serverName, requests[key])
		if inputCtx.Err() != nil {
			return nil, inputCtx.Err()
		}
		if err != nil {
			return nil, fmt.Errorf("MCP input cancelled")
		}
		if err := requests[key].ValidateResult(answer); err != nil {
			return nil, fmt.Errorf("invalid MCP input response")
		}
		answers[key] = answer
		abandoned = answer.Action != "accept"
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err := c.config.CheckReady(ctx); err != nil {
		return nil, err
	}
	if c.ctx.Err() != nil || c.generation.Load() != generation {
		return nil, fmt.Errorf("MCP input cancelled or authority changed")
	}
	next["inputResponses"] = answers
	return next, nil
}
