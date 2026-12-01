package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"gokin/internal/pluginpolicy"
)

// SDKExchange uses the host connection's correlated control protocol.
type SDKExchange func(context.Context, map[string]any) (json.RawMessage, error)

type sdkConnectionKey struct{}
type sdkConnection struct {
	ctx        context.Context
	exchange   SDKExchange
	id         string
	mu         sync.Mutex
	transports map[string]*sdkTransport
}

func ContextWithSDKConnection(ctx context.Context, exchange SDKExchange) context.Context {
	return context.WithValue(ctx, sdkConnectionKey{}, &sdkConnection{ctx: ctx, exchange: exchange, id: uuid.NewString(), transports: map[string]*sdkTransport{}})
}

type sdkServer struct {
	managedBySet   bool // Manager.mu, external entries only
	connection     *sdkConnection
	identity       string
	active         atomic.Bool
	disabled       atomic.Bool
	cleanup        sync.Once
	cleanupMu      sync.Mutex
	stopCleanup    func() bool
	policyMu       sync.RWMutex
	policies       map[string]string
	policyRevision uint64
}

var sdkServerName = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,128}$`)

// NewSDKServerConfig creates an in-memory, connection-owned configuration.
// A serialized transport:"sdk" cannot manufacture the private provenance.
func NewSDKServerConfig(ctx context.Context, name string, timeout time.Duration) (*ServerConfig, error) {
	if !sdkServerName.MatchString(name) {
		return nil, fmt.Errorf("invalid SDK MCP server name %q", name)
	}
	return newSDKOwnedServerConfig(ctx, name, timeout)
}

func newSDKOwnedServerConfig(ctx context.Context, name string, timeout time.Duration) (*ServerConfig, error) {
	connection, _ := ctx.Value(sdkConnectionKey{}).(*sdkConnection)
	if connection == nil || connection.exchange == nil {
		return nil, fmt.Errorf("SDK MCP requires an active host transport")
	}
	if err := connection.ctx.Err(); err != nil {
		return nil, err
	}
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	cfg := &ServerConfig{Name: name, Transport: "sdk", Timeout: timeout, PermissionLevel: "medium"}
	bindSDKGeneration(cfg, connection, false)
	return cfg, nil
}

func bindSDKGeneration(cfg *ServerConfig, connection *sdkConnection, disabled bool) {
	name := cfg.Name
	server := &sdkServer{connection: connection, identity: uuid.NewString()}
	server.active.Store(true)
	server.disabled.Store(disabled)
	cfg.sdk = server
	cfg.guard = func(ctx context.Context) error {
		if !server.active.Load() {
			return fmt.Errorf("SDK MCP server %q was removed or replaced", name)
		}
		if server.disabled.Load() {
			return fmt.Errorf("SDK MCP server %q is disabled", name)
		}
		return connection.ctx.Err()
	}
}

func (c *ServerConfig) SDKOwnedBy(ctx context.Context) bool {
	connection, _ := ctx.Value(sdkConnectionKey{}).(*sdkConnection)
	return c != nil && c.sdk != nil && c.sdk.connection == connection && c.sdk.active.Load() && connection.ctx.Err() == nil
}

func sdkConfigIdentity(cfg *ServerConfig) string {
	if cfg.sdk == nil {
		return ""
	}
	return cfg.sdk.connection.id + ":" + cfg.sdk.identity
}

func WatchSDKServerLifetime(cfg *ServerConfig, cleanup func()) {
	if cfg == nil || cfg.sdk == nil {
		return
	}
	cfg.sdk.cleanup.Do(func() {
		cfg.sdk.cleanupMu.Lock()
		defer cfg.sdk.cleanupMu.Unlock()
		if cfg.sdk.active.Load() {
			cfg.sdk.stopCleanup = context.AfterFunc(cfg.sdk.connection.ctx, cleanup)
		}
	})
}

func (cfg *ServerConfig) retireSDK() {
	if cfg == nil || cfg.sdk == nil {
		return
	}
	cfg.sdk.active.Store(false)
	connection := cfg.sdk.connection
	connection.mu.Lock()
	if transport := connection.transports[cfg.Name]; transport != nil && transport.server == cfg.sdk {
		transport.cancel()
		delete(connection.transports, cfg.Name)
	}
	connection.mu.Unlock()
	cfg.sdk.cleanupMu.Lock()
	stop := cfg.sdk.stopCleanup
	cfg.sdk.stopCleanup = nil
	cfg.sdk.cleanupMu.Unlock()
	if stop != nil {
		stop()
	}
}

type sdkQueuedMessage struct {
	message *JSONRPCMessage
	size    int
}
type sdkTransport struct {
	connection  *sdkConnection
	server      *sdkServer
	name        string
	ctx         context.Context
	cancel      context.CancelFunc
	queue       chan sdkQueuedMessage
	mu          sync.Mutex
	queuedBytes int
	identity    string
}

func newSDKTransport(cfg *ServerConfig) (Transport, error) {
	if cfg.sdk == nil {
		return nil, fmt.Errorf("SDK transport requires private host provenance")
	}
	connection := cfg.sdk.connection
	connection.mu.Lock()
	if err := cfg.CheckReady(connection.ctx); err != nil {
		connection.mu.Unlock()
		return nil, err
	}
	ctx, cancel := context.WithCancel(connection.ctx)
	t := &sdkTransport{connection: connection, server: cfg.sdk, name: cfg.Name, ctx: ctx, cancel: cancel, queue: make(chan sdkQueuedMessage, maxHTTPQueuedMessages), identity: uuid.NewString()}
	previous := connection.transports[cfg.Name]
	connection.transports[cfg.Name] = t
	connection.mu.Unlock()
	if previous != nil {
		_ = previous.Close()
	}
	return t, nil
}

func (t *sdkTransport) Close() error {
	t.cancel()
	t.connection.mu.Lock()
	if t.connection.transports[t.name] == t {
		delete(t.connection.transports, t.name)
	}
	t.connection.mu.Unlock()
	return nil
}

func (t *sdkTransport) Send(message *JSONRPCMessage) error { return t.SendContext(t.ctx, message) }

func (t *sdkTransport) SendContext(ctx context.Context, message *JSONRPCMessage) error {
	if message == nil {
		return fmt.Errorf("SDK MCP cannot send a nil message")
	}
	if err := t.ctx.Err(); err != nil {
		return err
	}
	owned := *message
	owned.JSONRPC = "2.0"
	if owned.IsRequest() {
		if _, ok := rpcIDKey(message.ID); !ok {
			return fmt.Errorf("invalid SDK MCP request ID")
		}
		owned.ID = t.wireID(message.ID)
	}
	if owned.IsNotification() && owned.Method == "notifications/cancelled" {
		params, err := jsonObject(owned.Params)
		if err != nil {
			return err
		}
		if id, exists := params["requestId"]; exists {
			if _, ok := rpcIDKey(id); !ok {
				return fmt.Errorf("invalid SDK MCP cancellation ID")
			}
			params["requestId"] = t.wireID(id)
		}
		owned.Params = params
	}
	data, err := json.Marshal(&owned)
	if err != nil {
		return err
	}
	if _, err := decodeSDKMessage(data); err != nil {
		return err
	}
	callCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(t.ctx, cancel)
	defer stop()
	reply, err := t.connection.exchange(callCtx, map[string]any{"subtype": "mcp_message", "server_name": t.name, "message": json.RawMessage(data)})
	if err != nil {
		return err
	}
	if err := callCtx.Err(); err != nil {
		return err
	}
	if err := t.ctx.Err(); err != nil {
		return err
	}
	// The official SDK acknowledges notifications and client responses with a
	// synthetic id:0. It is transport acknowledgement, never an MCP response.
	if !owned.IsRequest() {
		return nil
	}
	if len(reply) > int(maxHTTPResponseBodyBytes) {
		return fmt.Errorf("SDK MCP response exceeds 8 MiB")
	}
	if err := pluginpolicy.ValidateJSON(reply); err != nil {
		return err
	}
	var response struct {
		Message json.RawMessage `json:"mcp_response"`
	}
	if err := json.Unmarshal(reply, &response); err != nil {
		return err
	}
	result, err := decodeSDKMessage(response.Message)
	if err != nil {
		return err
	}
	if !result.IsResponse() || !sameJSONRPCID(result.ID, owned.ID) {
		return fmt.Errorf("SDK MCP response refers to a different request")
	}
	result.ID = message.ID
	return t.deliver(result, len(response.Message))
}

// SDK peers correlate responses by server name and JSON-RPC ID. A fresh
// native client restarts its integer counter, so namespace wire IDs by the
// transport generation to keep a late old answer out of the new conversation.
func (t *sdkTransport) wireID(id any) string {
	key, _ := rpcIDKey(id)
	return "gokin:" + t.identity + ":" + key
}

func (t *sdkTransport) Receive() (*JSONRPCMessage, error) {
	if t.ctx.Err() != nil {
		return nil, io.EOF
	}
	select {
	case <-t.ctx.Done():
		return nil, io.EOF
	case item := <-t.queue:
		t.mu.Lock()
		t.queuedBytes -= item.size
		t.mu.Unlock()
		return item.message, nil
	}
}

func (t *sdkTransport) deliver(message *JSONRPCMessage, size int) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.ctx.Err() != nil {
		return io.ErrClosedPipe
	}
	if t.queuedBytes+size > int(maxHTTPResponseBodyBytes) {
		return fmt.Errorf("SDK MCP queued messages exceed 8 MiB")
	}
	select {
	case t.queue <- sdkQueuedMessage{message: message, size: size}:
		t.queuedBytes += size
		return nil
	default:
		return fmt.Errorf("SDK MCP queued messages exceed %d records", maxHTTPQueuedMessages)
	}
}

func decodeSDKMessage(data []byte) (*JSONRPCMessage, error) {
	if len(data) > int(maxHTTPResponseBodyBytes) {
		return nil, fmt.Errorf("SDK MCP message exceeds 8 MiB")
	}
	if err := pluginpolicy.ValidateJSON(data); err != nil {
		return nil, err
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(data, &fields) != nil || fields == nil {
		return nil, fmt.Errorf("SDK MCP message must be an object")
	}
	var message JSONRPCMessage
	if err := decodeRPC(data, &message); err != nil {
		return nil, err
	}
	if message.JSONRPC != "2.0" {
		return nil, fmt.Errorf("SDK MCP requires JSON-RPC 2.0")
	}
	if message.ID != nil {
		if _, ok := rpcIDKey(message.ID); !ok {
			return nil, fmt.Errorf("invalid SDK MCP request ID")
		}
	}
	_, result := fields["result"]
	_, failure := fields["error"]
	if message.Method != "" {
		if result || failure {
			return nil, fmt.Errorf("SDK MCP requests cannot contain results")
		}
	} else if message.ID == nil || result == failure || failure && message.Error == nil {
		return nil, fmt.Errorf("invalid SDK MCP response envelope")
	}
	return &message, nil
}

// DeliverSDKMessage handles reverse traffic without waiting behind the SDK
// initialize worker, which may itself be awaiting this server's response.
func DeliverSDKMessage(ctx context.Context, data json.RawMessage) (map[string]any, error) {
	connection, _ := ctx.Value(sdkConnectionKey{}).(*sdkConnection)
	if connection == nil {
		return nil, fmt.Errorf("SDK MCP host transport is unavailable")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := connection.ctx.Err(); err != nil {
		return nil, err
	}
	if err := pluginpolicy.ValidateJSON(data); err != nil {
		return nil, err
	}
	var request struct {
		Subtype string          `json:"subtype"`
		Server  string          `json:"server_name"`
		Message json.RawMessage `json:"message"`
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		return nil, err
	}
	if request.Subtype != "mcp_message" {
		return nil, fmt.Errorf("expected mcp_message")
	}
	message, err := decodeSDKMessage(request.Message)
	if err != nil {
		return nil, err
	}
	if message.IsResponse() {
		return nil, fmt.Errorf("SDK MCP responses require their correlated control reply")
	}
	connection.mu.Lock()
	transport := connection.transports[request.Server]
	connection.mu.Unlock()
	if transport == nil {
		return nil, fmt.Errorf("SDK MCP server %q is not connected", request.Server)
	}
	if err := transport.deliver(message, len(request.Message)); err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}
