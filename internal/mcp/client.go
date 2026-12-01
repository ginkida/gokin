package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"gokin/internal/logging"
)

// NotificationHandler processes an unsolicited JSON-RPC notification from
// the server (ID is absent, Method is set). Called in its own goroutine —
// slow handlers do not block the receiveLoop.
type NotificationHandler func(method string, params any)

// Client handles JSON-RPC communication with an MCP server.
type Client struct {
	transport        Transport
	serverInfo       *ServerInfo
	tools            []*ToolInfo
	modelHiddenTools map[string]bool
	resources        []*Resource

	// Connection state
	initialized     bool
	protocolVersion string
	forceLegacy     bool
	taskRuntime     *TaskRuntime
	taskBinding     string
	subscription    *modernSubscription
	mu              sync.RWMutex

	// initMu serializes Initialize() calls so we send exactly one
	// initialize request per client. It must be SEPARATE from c.mu:
	// Initialize() does a full network round-trip via request() and
	// must not hold c.mu during that round-trip — handleMessage's
	// notification path takes c.mu.RLock() to read notificationHandler,
	// and a server-initiated notification arriving before the
	// InitializeResult would deadlock receiveLoop on RLock while
	// Initialize was holding the write lock waiting for that exact
	// response.
	initMu sync.Mutex

	// Request tracking
	nextID             int64
	pending            map[int64]chan *JSONRPCMessage
	pendingMu          sync.Mutex
	pendingBudgets     map[int64]*rpcBudget
	incomingMu         sync.Mutex
	incoming           map[string]*incomingRequest
	incomingActive     int
	urlElicitations    map[string]time.Time
	modernInputs       map[*rpcBudget]context.CancelFunc
	elicitationHandler ElicitationHandler
	generation         atomic.Uint64

	// Configuration
	serverName string
	config     *ServerConfig

	// Lifecycle
	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}

	// Reconnection state. Kept under a dedicated mutex so receiveLoop can
	// update backoff/consecutiveFails without contending with mu, which
	// request-level methods (Initialize, ListTools, etc.) hold across full
	// network round-trips — a pre-2026 deadlock we hit when the server
	// replied while a request was still in flight.
	reconnectMu          sync.Mutex
	backoff              time.Duration
	maxBackoff           time.Duration
	consecutiveFails     int
	maxReconnectAttempts int

	// Incoming unsolicited notifications (protected by mu).
	notificationHandler NotificationHandler

	// notifWg tracks in-flight notification handler goroutines launched by
	// handleMessage. Close waits for them (with a timeout) so shutdown
	// doesn't leave orphaned handler goroutines still doing network/registry
	// work after the client is gone.
	notifWg sync.WaitGroup
}

// NewClient creates a new MCP client with the specified transport.
func NewClient(ctx context.Context, cfg *ServerConfig) (*Client, error) {
	return newClient(ctx, ctx, cfg)
}

// Managed clients outlive a connect command's timeout/cancellation. Manager
// owns their Close; handshake requests still use the caller's bounded context.
func newManagedClient(ctx context.Context, cfg *ServerConfig) (*Client, error) {
	return newClient(ctx, context.WithoutCancel(ctx), cfg)
}

func createServerTransport(ctx context.Context, cfg *ServerConfig) (Transport, error) {
	if err := cfg.CheckReady(ctx); err != nil {
		return nil, err
	}
	if cfg.prepare != nil {
		if err := cfg.prepare(); err != nil {
			return nil, fmt.Errorf("prepare plugin MCP data directory: %w", err)
		}
	}
	if err := cfg.CheckReady(ctx); err != nil {
		return nil, err
	}
	var transport Transport
	var err error

	switch cfg.Transport {
	case "sdk":
		transport, err = newSDKTransport(cfg)
	case "stdio":
		transport, err = newStdioTransport(cfg.Command, cfg.Args, cfg.Env, cfg.WorkDir, cfg.literalEnv)
	case "http":
		transport, err = NewHTTPTransport(ctx, cfg.URL, cfg.Headers, cfg.Timeout)
	case "sse":
		transport, err = NewSSETransport(ctx, cfg.URL, cfg.Headers, cfg.Timeout)
	default:
		return nil, fmt.Errorf("unknown transport type: %s", cfg.Transport)
	}

	if err != nil {
		return nil, fmt.Errorf("failed to create transport: %w", err)
	}
	if cfg.Transport != "stdio" && cfg.Transport != "sdk" && !hasAuthorization(cfg.Headers) {
		provider, err := cfg.OAuthClient(ctx)
		if err != nil {
			if cfg.OAuth != nil {
				transport.Close()
				return nil, err
			}
		} else if cfg.OAuth != nil || provider.HasCredentials() {
			switch value := transport.(type) {
			case *HTTPTransport:
				value.oauth = provider
			case *SSETransport:
				value.oauth = provider
			}
		}
	}

	return transport, nil
}

func newClient(connectCtx, lifecycleCtx context.Context, cfg *ServerConfig) (*Client, error) {
	if err := cfg.CheckReady(connectCtx); err != nil {
		return nil, err
	}
	transport, err := createServerTransport(lifecycleCtx, cfg)
	if err != nil {
		return nil, err
	}
	if err := connectCtx.Err(); err != nil {
		_ = transport.Close()
		return nil, err
	}
	return newClientWithTransport(lifecycleCtx, cfg, transport), nil
}

// newClientWithTransport builds a client around an already-constructed
// transport. Used by NewClient and by tests that inject a fake transport.
func newClientWithTransport(ctx context.Context, cfg *ServerConfig, transport Transport) *Client {
	ctx, cancel := context.WithCancel(ctx)

	c := &Client{
		transport:            transport,
		serverName:           cfg.Name,
		forceLegacy:          os.Getenv("MCP_PROTOCOL_NEGOTIATION") == "legacy",
		config:               cfg,
		taskBinding:          taskFingerprint(cfg),
		pending:              make(map[int64]chan *JSONRPCMessage),
		pendingBudgets:       make(map[int64]*rpcBudget),
		incoming:             make(map[string]*incomingRequest),
		ctx:                  ctx,
		cancel:               cancel,
		done:                 make(chan struct{}),
		backoff:              100 * time.Millisecond,
		maxBackoff:           30 * time.Second,
		maxReconnectAttempts: 10,
	}

	// Start message receiver goroutine
	go c.receiveLoop()

	return c
}

// receiveLoop reads messages from the transport and routes them.
func (c *Client) receiveLoop() {
	defer close(c.done)

	for {
		select {
		case <-c.ctx.Done():
			return
		default:
		}

		c.mu.RLock()
		transport := c.transport
		c.mu.RUnlock()
		msg, err := transport.Receive()
		if err != nil {
			if c.ctx.Err() != nil {
				return
			}

			c.reconnectMu.Lock()
			c.consecutiveFails++
			fails := c.consecutiveFails
			c.reconnectMu.Unlock()

			logging.Warn("MCP receive error", "error", err, "consecutive_fails", fails)

			// Attempt reconnection with backoff
			if !c.reconnect() {
				return
			}
			continue
		}

		// Reset backoff on successful receive. Must NOT touch c.mu here —
		// a request() caller may be holding c.mu across its round-trip.
		c.reconnectMu.Lock()
		c.backoff = 100 * time.Millisecond
		c.consecutiveFails = 0
		c.reconnectMu.Unlock()

		c.handleMessageFrom(msg, transport)
	}
}

// reconnect attempts to recreate the transport with exponential backoff.
// Returns true if reconnection should continue, false to stop the receive loop.
func (c *Client) reconnect() bool {
	c.cancelServerRequests()
	c.reconnectMu.Lock()
	// Check if we've exceeded max reconnect attempts
	if c.consecutiveFails >= c.maxReconnectAttempts {
		fails := c.consecutiveFails
		c.reconnectMu.Unlock()
		logging.Error("MCP max reconnect attempts reached, giving up",
			"server", c.serverName,
			"attempts", fails)
		return false
	}
	currentBackoff := c.backoff
	// Exponential backoff: double each time, capped at maxBackoff
	c.backoff = c.backoff * 2
	if c.backoff > c.maxBackoff {
		c.backoff = c.maxBackoff
	}
	// Capture for log lines below — reading c.consecutiveFails outside the
	// lock would race with receiveLoop incrementing it.
	fails := c.consecutiveFails
	c.reconnectMu.Unlock()

	// c.config is set once in newClientWithTransport and never reassigned, so
	// reading fields on it is safe without a lock.
	cfg := c.config
	if cfg.Transport != "stdio" && cfg.Transport != "http" && cfg.Transport != "sse" {
		return false
	}

	logging.Info("MCP reconnecting", "server", c.serverName, "backoff", currentBackoff)

	backoffTimer := time.NewTimer(currentBackoff)
	select {
	case <-backoffTimer.C:
	case <-c.ctx.Done():
		backoffTimer.Stop()
		return false
	}

	if err := cfg.CheckReady(c.ctx); err != nil {
		return false
	}
	transport, err := createServerTransport(c.ctx, cfg)

	if err != nil {
		logging.Warn("MCP transport recreation failed", "error", err, "consecutive_fails", fails)
		return true // Keep trying (consecutiveFails will be checked next iteration)
	}

	// Swap transport
	c.mu.Lock()
	if c.ctx.Err() != nil {
		c.mu.Unlock()
		_ = transport.Close()
		return false
	}
	oldTransport := c.transport
	c.transport = transport
	c.generation.Add(1)
	c.initialized = false
	c.mu.Unlock()

	// Close old transport (ignore errors). Guard against nil in case the
	// original transport was never successfully created.
	if oldTransport != nil {
		_ = oldTransport.Close()
	}

	// Re-initialize using direct transport I/O.
	// We must NOT use Initialize() here because it calls request() which waits
	// for receiveLoop to deliver the response via handleMessage(). But we ARE
	// receiveLoop — so that would deadlock.
	if err := c.initializeDirect(); err != nil {
		logging.Warn("MCP re-initialize failed", "error", err, "consecutive_fails", fails)
		// A handshake rejection can leave the connection idle but open.
		// Closing it lets receiveLoop count the failure and retry.
		_ = transport.Close()
		return true // Keep trying (consecutiveFails will be checked next iteration)
	}

	logging.Info("MCP reconnected successfully", "server", c.serverName)
	return true
}

// initializeDirect performs MCP initialization using direct transport I/O.
// Called from reconnect() which runs inside receiveLoop — the normal
// Initialize() → request() path would deadlock because request() waits for
// receiveLoop to route the response, but receiveLoop is the caller.
func (c *Client) initializeDirect() error {
	timeout := c.config.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(c.ctx, timeout)
	defer cancel()
	if err := c.config.CheckReady(ctx); err != nil {
		return err
	}
	c.mu.RLock()
	transport := c.transport
	c.mu.RUnlock()
	watchDone := make(chan struct{})
	stopWatch := context.AfterFunc(ctx, func() {
		_ = transport.Close()
		close(watchDone)
	})
	defer func() {
		if !stopWatch() {
			<-watchDone
		}
	}()
	if c.isModern() {
		_, err := c.discoverModern(ctx, func(ctx context.Context, method string, params any) (*JSONRPCMessage, error) {
			id := atomic.AddInt64(&c.nextID, 1)
			if err := sendOn(ctx, transport, &JSONRPCMessage{ID: id, Method: method, Params: params}); err != nil {
				return nil, err
			}
			for {
				message, err := transport.Receive()
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				if err != nil {
					return nil, err
				}
				if message != nil && message.IsResponse() && sameJSONRPCID(message.ID, id) {
					if message.Error != nil {
						return nil, message.Error
					}
					return message, nil
				}
				c.handleMessageFrom(message, transport)
			}
		}, false)
		return err
	}
	params := &InitializeParams{
		ProtocolVersion: ProtocolVersion,
		ClientInfo: &ClientInfo{
			Name:    "gokin",
			Version: "1.0.0",
		},
		Capabilities: c.clientCapabilities(),
	}

	id := atomic.AddInt64(&c.nextID, 1)
	msg := &JSONRPCMessage{
		ID:     id,
		Method: MethodInitialize,
		Params: params,
	}

	if err := transport.Send(msg); err != nil {
		return fmt.Errorf("initialize send failed: %w", err)
	}

	// Read response directly from transport.
	// We're in receiveLoop, so we're the sole reader — no concurrent access.
	// The server was just started, so the initialize response should arrive quickly.
	var resp *JSONRPCMessage
	for {
		var err error
		resp, err = transport.Receive()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			return fmt.Errorf("initialize receive failed: %w", err)
		}
		if resp != nil && resp.IsResponse() && sameJSONRPCID(resp.ID, id) {
			break
		}
		// Notifications can precede the initialize response during reconnect too.
		c.handleMessage(resp)
	}

	if resp.Error != nil {
		return resp.Error
	}

	// Parse result
	resultBytes, err := json.Marshal(resp.Result)
	if err != nil {
		return fmt.Errorf("failed to marshal initialize result: %w", err)
	}

	var result InitializeResult
	if err := json.Unmarshal(resultBytes, &result); err != nil {
		return fmt.Errorf("failed to parse initialize result: %w", err)
	}
	if err := c.acceptProtocol(&result); err != nil {
		return err
	}

	// Send initialized notification
	if err := c.notify(MethodInitialized, nil); err != nil {
		return fmt.Errorf("failed to send initialized notification: %w", err)
	}

	// Update state under lock
	c.mu.Lock()
	c.serverInfo = result.ServerInfo
	c.initialized = true
	c.mu.Unlock()

	logging.Info("MCP server re-initialized",
		"name", c.serverName,
		"server", result.ServerInfo.Name,
		"version", result.ServerInfo.Version)

	return nil
}

// handleMessage routes an incoming message to the appropriate handler.
func (c *Client) handleMessage(msg *JSONRPCMessage) {
	c.mu.RLock()
	transport := c.transport
	c.mu.RUnlock()
	c.handleMessageFrom(msg, transport)
}

func (c *Client) handleMessageFrom(msg *JSONRPCMessage, transport Transport) {
	if msg == nil {
		logging.Warn("MCP received nil message")
		return
	}

	if msg.IsResponse() {
		// Route to pending request
		key, ok := rpcIDKey(msg.ID)
		var id int64
		if ok && len(key) > 2 && key[:2] == "n:" {
			var err error
			id, err = strconv.ParseInt(key[2:], 10, 64)
			ok = err == nil
		}
		if !ok || id <= 0 {
			logging.Warn("MCP response with invalid ID type", "id", msg.ID)
			return
		}

		c.pendingMu.Lock()
		ch, exists := c.pending[id]
		if exists {
			delete(c.pending, id)
		}
		c.pendingMu.Unlock()

		if exists {
			select {
			case ch <- msg:
			default:
				logging.Warn("MCP response channel full", "id", id)
			}
		} else {
			logging.Warn("MCP response for unknown request", "id", id)
		}
	} else if msg.IsRequest() {
		if c.isModern() {
			// Modern servers cannot send reverse JSON-RPC requests.
			c.cancel()
			c.cancelServerRequests()
			_ = transport.Close()
			return
		}
		c.handleServerRequest(msg, transport)
	} else if msg.IsNotification() {
		if c.isModern() && !c.acceptModernNotification(msg) {
			return
		}
		if msg.Method == "notifications/elicitation/complete" && !c.completeURLElicitation(msg.Params) {
			return
		}
		if msg.Method == "notifications/cancelled" {
			if p, ok := msg.Params.(map[string]any); ok {
				c.cancelIncoming(p["requestId"])
			}
			return
		}
		logging.Debug("MCP notification received", "method", msg.Method)
		c.mu.RLock()
		h := c.notificationHandler
		c.mu.RUnlock()
		if h != nil {
			// Run the handler in its own goroutine so a slow handler can't
			// stall the transport receive pump. Track via notifWg so Close
			// can wait for in-flight handlers.
			method := msg.Method
			params := msg.Params
			c.notifWg.Add(1)
			go func() {
				defer c.notifWg.Done()
				defer func() {
					if r := recover(); r != nil {
						logging.Warn("MCP notification handler panic",
							"server", c.serverName,
							"method", method,
							"recover", r)
					}
				}()
				h(method, params)
			}()
		}
	}
}

// SetNotificationHandler installs a handler for unsolicited JSON-RPC
// notifications such as notifications/tools/list_changed. Safe to call at
// any time — each notification runs the currently-installed handler.
// Passing nil removes the handler.
func (c *Client) SetNotificationHandler(h NotificationHandler) {
	c.mu.Lock()
	c.notificationHandler = h
	c.mu.Unlock()
	if h != nil {
		c.startModernSubscription()
	} else {
		c.stopModernSubscription()
	}
}

// request sends a request and waits for a response.
func (c *Client) requestOnce(ctx context.Context, method string, params any) (*JSONRPCMessage, error) {
	if err := c.ctx.Err(); err != nil {
		return nil, err
	}
	if err := c.config.CheckReady(ctx); err != nil {
		return nil, err
	}
	id := atomic.AddInt64(&c.nextID, 1)
	timeout := c.config.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	budget := rpcBudgetFrom(ctx)
	if budget == nil {
		budget = newRPCBudget(ctx, timeout)
		budget.canElicit = canElicitDuring(ctx, method)
		defer budget.close()
		ctx = budget
	}
	stopClient := context.AfterFunc(c.ctx, func() { budget.cancel(context.Canceled) })
	defer stopClient()
	modern := method == MethodDiscover || method != MethodInitialize && c.isModern()
	if modern {
		var err error
		params, err = c.modernParams(ctx, method, params)
		if err != nil {
			return nil, err
		}
	}

	// Create response channel
	respCh := make(chan *JSONRPCMessage, 1)
	c.pendingMu.Lock()
	c.pending[id] = respCh
	if c.pendingBudgets == nil {
		c.pendingBudgets = make(map[int64]*rpcBudget)
	}
	c.pendingBudgets[id] = budget
	c.pendingMu.Unlock()

	// Clean up on return
	defer func() {
		c.pendingMu.Lock()
		delete(c.pending, id)
		delete(c.pendingBudgets, id)
		c.pendingMu.Unlock()
	}()

	// Build and send request
	msg := &JSONRPCMessage{
		ID:     id,
		Method: method,
		Params: params,
	}

	// Snapshot transport under the read lock so reconnect() cannot replace
	// the pointer between our read and the Send call (data race with c.mu.Lock
	// in reconnect() line that swaps c.transport).
	c.mu.RLock()
	transport := c.transport
	c.mu.RUnlock()
	defer func() {
		if budget.Err() != nil || ctx.Err() != nil {
			c.cancelRequestsForBudget(budget)
			if c.ctx.Err() == nil && method != MethodInitialize && (!modern || c.config.Transport == "stdio") && c.config.CheckReady(c.ctx) == nil {
				notifyCtx, stop := context.WithTimeout(c.ctx, 300*time.Millisecond)
				defer stop()
				_ = sendOn(notifyCtx, transport, &JSONRPCMessage{Method: "notifications/cancelled", Params: map[string]any{"requestId": id, "reason": "Client request cancelled"}})
			}
		}
	}()

	var sendErr error
	if sender, ok := transport.(interface {
		SendContext(context.Context, *JSONRPCMessage) error
	}); ok {
		sendErr = sender.SendContext(ctx, msg)
	} else {
		sendErr = transport.Send(msg)
	}
	if sendErr != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("failed to send request: %w", sendErr)
	}

	// Wait for response with timeout
	select {
	case resp := <-respCh:
		if resp.Error != nil {
			if !modern && resp.Error.Code == -32042 && budget.canElicit {
				return nil, c.handleURLElicitationRequired(ctx, resp.Error)
			}
			return nil, resp.Error
		}
		return resp, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-c.ctx.Done():
		return nil, c.ctx.Err()
	}
}

// notify sends a notification (no response expected).
func (c *Client) notify(method string, params any) error {
	if err := c.config.CheckReady(c.ctx); err != nil {
		return err
	}
	c.mu.RLock()
	transport := c.transport
	c.mu.RUnlock()

	msg := &JSONRPCMessage{
		Method: method,
		Params: params,
	}
	return transport.Send(msg)
}

// Initialize initializes the connection with the MCP server.
//
// Locking discipline: takes c.initMu to serialize concurrent Initialize
// calls, but does NOT hold c.mu across the network round-trip. Holding
// c.mu (write) here would deadlock receiveLoop's notification path
// (handleMessage → c.mu.RLock to read notificationHandler) any time a
// server emits a notification before the InitializeResult — see the
// regression test in client_init_deadlock_test.go.
func (c *Client) Initialize(ctx context.Context) error {
	c.initMu.Lock()
	defer c.initMu.Unlock()

	c.mu.RLock()
	already := c.initialized
	c.mu.RUnlock()
	if already {
		return nil
	}
	if modern, err := c.discoverModern(ctx, c.requestOnce, true); modern || err != nil {
		return err
	}

	// Send initialize request
	params := &InitializeParams{
		ProtocolVersion: ProtocolVersion,
		ClientInfo: &ClientInfo{
			Name:    "gokin",
			Version: "1.0.0",
		},
		Capabilities: c.clientCapabilities(),
	}

	resp, err := c.request(ctx, MethodInitialize, params)
	if err != nil {
		return fmt.Errorf("initialize failed: %w", err)
	}

	// Parse result
	resultBytes, err := json.Marshal(resp.Result)
	if err != nil {
		return fmt.Errorf("failed to marshal initialize result: %w", err)
	}

	var result InitializeResult
	if err := json.Unmarshal(resultBytes, &result); err != nil {
		return fmt.Errorf("failed to parse initialize result: %w", err)
	}
	if err := c.acceptProtocol(&result); err != nil {
		return err
	}

	// Send initialized notification before publishing state — if the
	// server rejects it we don't want IsInitialized() to start returning
	// true.
	if err := c.notify(MethodInitialized, nil); err != nil {
		return fmt.Errorf("failed to send initialized notification: %w", err)
	}

	// Publish state under c.mu briefly. By this point all network I/O
	// is done so receiveLoop won't be blocked behind us.
	c.mu.Lock()
	c.serverInfo = result.ServerInfo
	c.initialized = true
	c.mu.Unlock()

	logging.Info("MCP server initialized",
		"name", c.serverName,
		"server", result.ServerInfo.Name,
		"version", result.ServerInfo.Version)

	return nil
}

func (c *Client) acceptProtocol(result *InitializeResult) error {
	if result.ServerInfo == nil || result.ServerInfo.Name == "" {
		return fmt.Errorf("MCP initialize result is missing serverInfo.name")
	}
	switch result.ProtocolVersion {
	case "2024-11-05", "2025-03-26", "2025-06-18", "2025-11-25":
	default:
		return fmt.Errorf("unsupported MCP protocol version %q", result.ProtocolVersion)
	}
	c.mu.RLock()
	transport := c.transport
	c.mu.RUnlock()
	if setter, ok := transport.(interface{ SetProtocolVersion(string) }); ok {
		setter.SetProtocolVersion(result.ProtocolVersion)
	}
	c.mu.Lock()
	c.protocolVersion = result.ProtocolVersion
	c.mu.Unlock()
	return nil
}

// callTyped runs the shared typed-RPC dance every post-initialize method needs:
// initialized check, request, re-marshal of the untyped resp.Result, unmarshal
// into out. Errors are labelled with the JSON-RPC method name ("tools/list
// failed: …"). Initialize itself must NOT use this — it runs before
// initialized=true and has bespoke capability handling.
func (c *Client) callTyped(ctx context.Context, method string, params any, out any) error {
	c.mu.RLock()
	if !c.initialized {
		c.mu.RUnlock()
		return fmt.Errorf("client not initialized")
	}
	c.mu.RUnlock()

	resp, err := c.request(ctx, method, params)
	if err != nil {
		return fmt.Errorf("%s failed: %w", method, err)
	}

	resultBytes, err := json.Marshal(resp.Result)
	if err != nil {
		return fmt.Errorf("failed to marshal %s result: %w", method, err)
	}
	if err := json.Unmarshal(resultBytes, out); err != nil {
		return fmt.Errorf("failed to parse %s result: %w", method, err)
	}
	return nil
}

// ListTools retrieves the list of tools from the server.
func (c *Client) ListTools(ctx context.Context) ([]*ToolInfo, error) {
	var result ListToolsResult
	if err := c.callTyped(ctx, MethodToolsList, nil, &result); err != nil {
		return nil, err
	}
	if c.isModern() {
		c.mu.RLock()
		transport := c.transport
		c.mu.RUnlock()
		if httpTransport, ok := transport.(*HTTPTransport); ok {
			plans := map[string][]headerBinding{}
			invalid := map[string]bool{}
			valid := make([]*ToolInfo, 0, len(result.Tools))
			for _, tool := range result.Tools {
				if tool == nil {
					continue
				}
				document := tool.schemaDocument
				if document == nil && tool.InputSchema != nil {
					document, _ = jsonObject(tool.InputSchema)
				}
				bindings, err := compileHeaderBindings(document)
				if err != nil {
					invalid[tool.Name] = true
					logging.Warn("MCP tool excluded: invalid header annotations", "server", c.serverName, "tool", tool.Name)
					continue
				}
				plans[tool.Name] = bindings
				valid = append(valid, tool)
			}
			result.Tools = valid
			httpTransport.mu.Lock()
			httpTransport.toolHeaders = plans
			httpTransport.invalidToolHeaders = invalid
			httpTransport.mu.Unlock()
		}
	}

	hidden := make(map[string]bool)
	for _, tool := range result.Tools {
		if tool != nil && tool.modelHidden {
			hidden[tool.Name] = true
		}
	}
	c.mu.Lock()
	c.tools, c.modelHiddenTools = result.Tools, hidden
	c.mu.Unlock()

	logging.Debug("MCP tools listed",
		"server", c.serverName,
		"count", len(result.Tools))

	return result.Tools, nil
}

// CallTool calls a tool on the MCP server.
func (c *Client) CallTool(ctx context.Context, name string, args map[string]any) (*CallToolResult, error) {
	if err := c.config.checkSDKToolPolicy(ctx, name, args); err != nil {
		return nil, err
	}
	c.mu.RLock()
	runtime := c.taskRuntime
	c.mu.RUnlock()
	var owner string
	if runtime != nil && c.tasksSupported() && canElicitDuring(ctx, MethodToolsCall) {
		owner = runtime.prepareCall(ctx)
		if owner != "" {
			defer runtime.finishCall()
			callCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			stop := context.AfterFunc(runtime.ctx, cancel)
			defer stop()
			ctx = callCtx
			authentication, err := c.taskAuthenticationBinding(ctx)
			if err != nil {
				owner = ""
			} else {
				ctx = context.WithValue(ctx, taskRequestKey{}, taskRequestScope{owner: owner, authentication: authentication, foreground: runtime.waitForTasks})
			}
		}
	}
	if c.isModern() {
		c.mu.RLock()
		transport := c.transport
		c.mu.RUnlock()
		if httpTransport, ok := transport.(*HTTPTransport); ok {
			httpTransport.mu.Lock()
			unknown := httpTransport.toolHeaders == nil
			httpTransport.mu.Unlock()
			if unknown {
				if _, err := c.ListTools(ctx); err != nil {
					return nil, err
				}
			}
		}
	}
	params := &CallToolParams{
		Name:      name,
		Arguments: args,
	}

	var rawJSON json.RawMessage
	if !c.modelCanCallTool(name) {
		return nil, fmt.Errorf("MCP tool is unavailable to the model")
	}
	if err := c.callTyped(ctx, MethodToolsCall, params, &rawJSON); err != nil {
		return nil, err
	}
	raw, err := jsonObject(rawJSON)
	if err != nil {
		return nil, err
	}
	if raw["resultType"] == "task" {
		if runtime == nil || owner == "" {
			return nil, fmt.Errorf("MCP server returned a task without client permission; do not repeat the original operation")
		}
		info, err := runtime.adopt(ctx, owner, c, name, raw)
		if err != nil {
			return nil, err
		}
		if runtime.waitForTasks {
			return runtime.waitForToolTask(ctx, info.ID)
		}
		return &CallToolResult{Task: &info}, nil
	}
	data, err := json.Marshal(raw)
	if err != nil {
		return nil, err
	}
	var result CallToolResult
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if err := decoder.Decode(&result); err != nil {
		return nil, err
	}

	logging.Debug("MCP tool called",
		"server", c.serverName,
		"tool", name,
		"is_error", result.IsError)

	return &result, nil
}

func (c *Client) modelCanCallTool(name string) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return !c.modelHiddenTools[name]
}

// ListResources retrieves the list of resources from the server.
func (c *Client) ListResources(ctx context.Context) ([]*Resource, error) {
	var result ListResourcesResult
	if err := c.callTyped(ctx, MethodResourcesList, nil, &result); err != nil {
		return nil, err
	}

	c.mu.Lock()
	c.resources = result.Resources
	c.mu.Unlock()

	logging.Debug("MCP resources listed",
		"server", c.serverName,
		"count", len(result.Resources))

	return result.Resources, nil
}

// ReadResource fetches the contents of a single resource by URI.
func (c *Client) ReadResource(ctx context.Context, uri string) (*ReadResourceResult, error) {
	var result ReadResourceResult
	if err := c.callTyped(ctx, MethodResourcesRead, ReadResourceParams{URI: uri}, &result); err != nil {
		return nil, err
	}

	logging.Debug("MCP resource read", "server", c.serverName, "uri", uri, "parts", len(result.Contents))
	return &result, nil
}

// ListPrompts retrieves the list of prompt templates from the server. Mirrors
// ListResources; no client-side cache (the resources cache field is write-only,
// not worth duplicating).
func (c *Client) ListPrompts(ctx context.Context) ([]*Prompt, error) {
	var result ListPromptsResult
	if err := c.callTyped(ctx, MethodPromptsList, nil, &result); err != nil {
		return nil, err
	}

	logging.Debug("MCP prompts listed", "server", c.serverName, "count", len(result.Prompts))
	return result.Prompts, nil
}

// GetPrompt fetches a single prompt template by name, rendered by the server
// with the supplied arguments. Mirrors ReadResource.
func (c *Client) GetPrompt(ctx context.Context, name string, arguments map[string]any) (*GetPromptResult, error) {
	var result GetPromptResult
	if err := c.callTyped(ctx, MethodPromptsGet, GetPromptParams{Name: name, Arguments: arguments}, &result); err != nil {
		return nil, err
	}

	logging.Debug("MCP prompt fetched", "server", c.serverName, "name", name, "messages", len(result.Messages))
	return &result, nil
}

// GetServerInfo returns information about the connected server.
func (c *Client) GetServerInfo() *ServerInfo {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.serverInfo
}

// GetServerName returns the configured server name.
func (c *Client) GetServerName() string {
	return c.serverName
}

// IsInitialized returns whether the client has been initialized.
func (c *Client) IsInitialized() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.initialized
}

// ConsecutiveFails returns the number of consecutive receive failures.
func (c *Client) ConsecutiveFails() int {
	c.reconnectMu.Lock()
	defer c.reconnectMu.Unlock()
	return c.consecutiveFails
}

// Close closes the client and releases resources.
func (c *Client) Close() error {
	c.cancel()
	c.cancelServerRequests()
	// Receive may be blocked in pipe/socket I/O. Close the owned transport
	// before waiting for receiveLoop; cancellation alone cannot unblock it.
	c.mu.RLock()
	transport := c.transport
	c.mu.RUnlock()
	closeErr := transport.Close()

	// Wait for receive loop to finish
	closeTimer := time.NewTimer(5 * time.Second)
	select {
	case <-c.done:
		closeTimer.Stop()
	case <-closeTimer.C:
		logging.Warn("MCP client receive loop did not stop in time")
	}

	// Wait for any in-flight notification handlers. Capped at 2s so a
	// pathologically slow or hung handler can't block shutdown indefinitely.
	notifDone := make(chan struct{})
	go func() {
		c.notifWg.Wait()
		close(notifDone)
	}()
	notifTimer := time.NewTimer(2 * time.Second)
	select {
	case <-notifDone:
		notifTimer.Stop()
	case <-notifTimer.C:
		logging.Warn("MCP notification handlers still running at close",
			"server", c.serverName)
	}

	if closeErr != nil {
		return fmt.Errorf("failed to close transport: %w", closeErr)
	}

	logging.Debug("MCP client closed", "server", c.serverName)
	return nil
}

// Ping sends a ping request to verify the connection is alive.
func (c *Client) Ping(ctx context.Context) error {
	c.mu.RLock()
	if !c.initialized {
		c.mu.RUnlock()
		return fmt.Errorf("client not initialized")
	}
	c.mu.RUnlock()

	_, err := c.request(ctx, MethodPing, nil)
	return err
}
