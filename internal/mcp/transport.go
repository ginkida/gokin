package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"gokin/internal/logging"
	"gokin/internal/mcpauth"
)

// Transport defines the interface for MCP transport implementations.
type Transport interface {
	// Send sends a JSON-RPC message to the server.
	Send(msg *JSONRPCMessage) error

	// Receive receives a JSON-RPC message from the server.
	// Returns io.EOF when the transport is closed.
	Receive() (*JSONRPCMessage, error)

	// Close closes the transport connection.
	Close() error
}

// Streamable HTTP responses can contain tool output, so the limit is higher
// than the line-oriented stdio ceiling while still preventing an untrusted MCP
// server from growing the client process without bound.
const maxHTTPResponseBodyBytes int64 = 8 << 20

// SSE streams may contain results and interleaved notifications. Keep pending
// delivery bounded across requests, while allowing realistic bursts.
const maxHTTPQueuedMessages = 256

// SafeEnvVars is the whitelist of environment variables passed to MCP server processes.
// This prevents leaking sensitive environment variables like API keys.
var SafeEnvVars = []string{
	"PATH",
	"HOME",
	"USER",
	"SHELL",
	"TERM",
	"LANG",
	"LC_ALL",
	"LC_CTYPE",
	"TMPDIR",
	"TMP",
	"TEMP",
	"XDG_CONFIG_HOME",
	"XDG_DATA_HOME",
	"XDG_CACHE_HOME",
	"XDG_RUNTIME_DIR",
	// Node/npm
	"NODE_PATH",
	"NPM_CONFIG_PREFIX",
	// Python
	"PYTHONPATH",
	"VIRTUAL_ENV",
}

// buildSafeEnv creates a sanitized environment for MCP server process execution.
func buildSafeEnv() []string {
	env := make([]string, 0, len(SafeEnvVars))
	for _, key := range SafeEnvVars {
		if val := os.Getenv(key); val != "" {
			env = append(env, key+"="+val)
		}
	}
	// Always set a safe PATH if not already set
	hasPath := false
	for _, e := range env {
		if strings.HasPrefix(e, "PATH=") {
			hasPath = true
			break
		}
	}
	if !hasPath {
		env = append(env, "PATH=/usr/local/bin:/usr/bin:/bin")
	}
	return env
}

// StdioTransport communicates with an MCP server via stdio.
type StdioTransport struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout io.ReadCloser
	stderr io.ReadCloser

	encoder *json.Encoder
	scanner *bufio.Scanner

	mu       sync.Mutex
	closed   bool
	sendOnce sync.Once
	sendGate chan struct{}

	// For stderr logging
	stderrDone chan struct{}
}

// NewStdioTransport creates a new stdio transport by starting the specified command.
func NewStdioTransport(command string, args []string, env map[string]string) (*StdioTransport, error) {
	return NewStdioTransportWithWorkDir(command, args, env, "")
}

// NewStdioTransportWithWorkDir creates a stdio transport whose process starts
// in workDir. An empty workDir preserves the historical inherited-directory
// behavior. A non-empty workDir must be an absolute, existing directory so a
// reconnect cannot silently resolve it relative to a different process cwd.
//
// Setting a working directory deliberately does not widen the environment
// inherited by the MCP server. Both managed and third-party servers continue
// to receive only buildSafeEnv plus explicitly configured values.
func NewStdioTransportWithWorkDir(command string, args []string, env map[string]string, workDir string) (*StdioTransport, error) {
	return newStdioTransport(command, args, env, workDir, false)
}

func newStdioTransport(command string, args []string, env map[string]string, workDir string, literalEnv bool) (*StdioTransport, error) {
	cleanWorkDir, err := validateStdioWorkDir(workDir)
	if err != nil {
		return nil, err
	}

	cmd := exec.Command(command, args...)
	configureServerProcessGroup(cmd)
	if cleanWorkDir != "" {
		cmd.Dir = cleanWorkDir
	}

	// Use sanitized environment to prevent leaking sensitive env vars
	cmd.Env = buildSafeEnv()

	// Add user-specified env vars — only expand variables that are already in the
	// safe env list. os.ExpandEnv would leak any secret from the parent process
	// (ANTHROPIC_API_KEY, GITHUB_TOKEN, etc.) to potentially untrusted MCP servers.
	safeEnvMap := make(map[string]string, len(cmd.Env))
	for _, entry := range cmd.Env {
		if k, v, ok := strings.Cut(entry, "="); ok {
			safeEnvMap[k] = v
		}
	}
	for k, v := range env {
		expanded := v
		if !literalEnv {
			expanded = os.Expand(v, func(key string) string {
				if val, ok := safeEnvMap[key]; ok {
					return val
				}
				return "${" + key + "}" // keep unexpanded — don't leak parent env
			})
		}
		cmd.Env = append(cmd.Env, k+"="+expanded)
	}

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("failed to get stdin pipe: %w", err)
	}

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		if closeErr := stdin.Close(); closeErr != nil {
			logging.Debug("error closing stdin during cleanup", "error", closeErr)
		}
		return nil, fmt.Errorf("failed to get stdout pipe: %w", err)
	}

	stderr, err := cmd.StderrPipe()
	if err != nil {
		if closeErr := stdin.Close(); closeErr != nil {
			logging.Debug("error closing stdin during cleanup", "error", closeErr)
		}
		if closeErr := stdout.Close(); closeErr != nil {
			logging.Debug("error closing stdout during cleanup", "error", closeErr)
		}
		return nil, fmt.Errorf("failed to get stderr pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		if closeErr := stdin.Close(); closeErr != nil {
			logging.Debug("error closing stdin during cleanup", "error", closeErr)
		}
		if closeErr := stdout.Close(); closeErr != nil {
			logging.Debug("error closing stdout during cleanup", "error", closeErr)
		}
		if closeErr := stderr.Close(); closeErr != nil {
			logging.Debug("error closing stderr during cleanup", "error", closeErr)
		}
		return nil, fmt.Errorf("failed to start MCP server: %w", err)
	}

	t := &StdioTransport{
		cmd:        cmd,
		stdin:      stdin,
		stdout:     stdout,
		stderr:     stderr,
		encoder:    json.NewEncoder(stdin),
		scanner:    bufio.NewScanner(stdout),
		stderrDone: make(chan struct{}),
	}

	// Set a reasonable buffer size for the scanner (1MB)
	const maxScannerBuffer = 1024 * 1024
	t.scanner.Buffer(make([]byte, 0, 64*1024), maxScannerBuffer)

	// Start stderr logging goroutine
	go t.logStderr()

	logging.Debug("MCP stdio transport started",
		"command", command,
		"arg_count", len(args),
		"work_dir", cleanWorkDir,
		"pid", cmd.Process.Pid)

	return t, nil
}

func validateStdioWorkDir(workDir string) (string, error) {
	if workDir == "" {
		return "", nil
	}

	// filepath.FromSlash makes caller-provided slash paths obey the current
	// platform's path rules before the absolute/traversal checks below.
	workDir = filepath.FromSlash(workDir)
	if !filepath.IsAbs(workDir) {
		return "", fmt.Errorf("invalid MCP stdio work directory %q: must be absolute", workDir)
	}
	for _, part := range strings.Split(workDir, string(filepath.Separator)) {
		if part == ".." {
			return "", fmt.Errorf("invalid MCP stdio work directory %q: parent traversal is not allowed", workDir)
		}
	}

	cleanWorkDir := filepath.Clean(workDir)
	info, err := os.Stat(cleanWorkDir)
	if err != nil {
		return "", fmt.Errorf("invalid MCP stdio work directory %q: %w", cleanWorkDir, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("invalid MCP stdio work directory %q: not a directory", cleanWorkDir)
	}
	return cleanWorkDir, nil
}

// logStderr reads and logs stderr output from the MCP server.
func (t *StdioTransport) logStderr() {
	defer close(t.stderrDone)
	scanner := bufio.NewScanner(t.stderr)
	for scanner.Scan() {
		line := scanner.Text()
		logging.Debug("MCP server stderr", "line", line)
	}
}

// Send sends a JSON-RPC message to the server.
func (t *StdioTransport) Send(msg *JSONRPCMessage) error {
	return t.SendContext(context.Background(), msg)
}

// SendContext bounds pipe writes as well as response waits. A server that
// stops reading stdin must not hold startup past its handshake deadline.
func (t *StdioTransport) SendContext(parent context.Context, msg *JSONRPCMessage) error {
	ctx, cancel := context.WithTimeout(parent, 30*time.Second)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return err
	}
	t.sendOnce.Do(func() { t.sendGate = make(chan struct{}, 1) })
	select {
	case t.sendGate <- struct{}{}:
		defer func() { <-t.sendGate }()
	case <-ctx.Done():
		return ctx.Err()
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}

	if t.closed {
		return fmt.Errorf("transport is closed")
	}
	// Only the active writer may tear down its pipe. Join a running callback
	// before releasing ownership so it cannot close a subsequent send's pipe.
	cancelled := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(cancelled)
		if t.stdin != nil {
			_ = t.stdin.Close()
		}
	})
	defer func() {
		if !stop() {
			<-cancelled
		}
	}()

	// Ensure JSONRPC version is set
	msg.JSONRPC = "2.0"

	// Encode as JSON followed by newline (JSON-RPC over stdio convention)
	if err := t.encoder.Encode(msg); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("failed to encode message: %w", err)
	}

	logging.Debug("MCP message sent",
		"method", msg.Method,
		"id", msg.ID)

	return nil
}

// Receive receives a JSON-RPC message from the server.
func (t *StdioTransport) Receive() (*JSONRPCMessage, error) {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return nil, io.EOF
	}
	t.mu.Unlock()

	// Read next line
	if !t.scanner.Scan() {
		if err := t.scanner.Err(); err != nil {
			return nil, fmt.Errorf("scanner error: %w", err)
		}
		return nil, io.EOF
	}

	line := t.scanner.Text()
	if line == "" {
		// Skip empty lines
		return t.Receive()
	}

	var msg JSONRPCMessage
	if err := decodeRPC([]byte(line), &msg); err != nil {
		return nil, fmt.Errorf("failed to parse JSON-RPC message: %w", err)
	}

	logging.Debug("MCP message received",
		"method", msg.Method,
		"id", msg.ID,
		"has_error", msg.Error != nil)

	return &msg, nil
}

// Close closes the transport and terminates the server process.
func (t *StdioTransport) Close() error {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.closed {
		return nil
	}
	t.closed = true

	// Close stdin first to signal the server to exit
	if t.stdin != nil {
		_ = t.stdin.Close()
	}
	if t.stdout != nil {
		_ = t.stdout.Close()
	}
	if t.stderr != nil {
		_ = t.stderr.Close()
	}

	// Wait for stderr logging to complete
	stderrTimer := time.NewTimer(time.Second)
	select {
	case <-t.stderrDone:
		stderrTimer.Stop()
	case <-stderrTimer.C:
		// Don't wait forever
	}

	// Give the process a chance to exit gracefully
	done := make(chan error, 1)
	go func() {
		done <- t.cmd.Wait()
	}()

	processTimer := time.NewTimer(5 * time.Second)
	select {
	case <-done:
		// Process exited cleanly
		processTimer.Stop()
		logging.Debug("MCP server process exited")
	case <-processTimer.C:
		// Kill if it doesn't exit in time
		logging.Warn("MCP server not responding, killing process")
		killServerProcessTree(t.cmd)
		select {
		case <-done:
		case <-time.After(time.Second):
			return fmt.Errorf("MCP process did not exit after forced termination")
		}
	}

	return nil
}

// HTTPTransport communicates with an MCP server via HTTP (Streamable HTTP).
type HTTPTransport struct {
	url     string
	headers map[string]string
	timeout time.Duration
	client  *http.Client
	oauth   *mcpauth.Client

	// For receiving messages (long-polling or SSE)
	recvChan chan *JSONRPCMessage
	errChan  chan error
	recvMu   sync.Mutex // serializes all-or-nothing response batch delivery

	mu     sync.Mutex
	closed bool
	// sessionID is the Mcp-Session-Id the server assigns on initialize (modern
	// "Streamable HTTP" transport); echoed back on every subsequent request.
	sessionID            string
	protocolVersion      string
	toolHeaders          map[string][]headerBinding
	invalidToolHeaders   map[string]bool
	notificationsStarted bool
	notificationsDone    chan struct{}
	ctx                  context.Context
	cancel               context.CancelFunc
}

// NewHTTPTransport creates a new HTTP transport.
func NewHTTPTransport(ctx context.Context, url string, headers map[string]string, timeout time.Duration) (*HTTPTransport, error) {
	if timeout == 0 {
		timeout = 30 * time.Second
	}

	ctx, cancel := context.WithCancel(ctx)
	headerSnapshot := make(map[string]string, len(headers))
	for key, value := range headers {
		headerSnapshot[key] = value
	}

	t := &HTTPTransport{
		url:      url,
		headers:  headerSnapshot,
		timeout:  timeout,
		recvChan: make(chan *JSONRPCMessage, maxHTTPQueuedMessages),
		errChan:  make(chan error, 1),
		ctx:      ctx,
		cancel:   cancel,
		client: &http.Client{
			Timeout:       timeout,
			CheckRedirect: checkHTTPRedirect,
		},
	}

	logging.Debug("MCP HTTP transport created")

	return t, nil
}

func httpOrigin(address string) string {
	parsed, err := url.Parse(address)
	if err != nil || parsed.Host == "" {
		return "(invalid origin)"
	}
	return parsed.Scheme + "://" + parsed.Host
}

func checkHTTPRedirect(req *http.Request, via []*http.Request) error {
	if len(via) > 5 {
		return fmt.Errorf("MCP server exceeded 5 redirects; refusing to forward credentials")
	}
	previous := via[len(via)-1].URL
	if !strings.EqualFold(req.URL.Host, via[0].URL.Host) ||
		!(req.URL.Scheme == previous.Scheme || previous.Scheme == "http" && req.URL.Scheme == "https") {
		return fmt.Errorf("MCP server redirected to another origin (%s); refusing to forward credentials", httpOrigin(req.URL.String()))
	}
	return nil
}

// net/http wraps connection, redirect and parse failures with the full URL.
// Keep its error semantics (including cancellation/timeout) without retaining
// expanded credentials or private paths in diagnostics.
func sanitizeHTTPError(err error) error {
	var requestError *url.Error
	if errors.As(err, &requestError) {
		return &url.Error{Op: requestError.Op, URL: httpOrigin(requestError.URL), Err: sanitizeHTTPError(requestError.Err)}
	}
	return err
}

// Send sends a JSON-RPC message to the server via HTTP POST.
func (t *HTTPTransport) Send(msg *JSONRPCMessage) error {
	return t.SendContext(t.ctx, msg)
}

// SendContext lets a handshake or tool timeout bound the HTTP request while
// the transport's independent lifetime still owns its long-lived connection.
func (t *HTTPTransport) SendContext(caller context.Context, msg *JSONRPCMessage) error {
	if err := t.sendContext(caller, msg); err != nil {
		return err
	}
	if msg.Method == MethodInitialized {
		t.startNotifications()
	}
	return nil
}

func (t *HTTPTransport) sendContext(caller context.Context, msg *JSONRPCMessage) error {
	return t.sendToContext(caller, msg, t.url)
}

func (t *HTTPTransport) sendToContext(caller context.Context, msg *JSONRPCMessage, address string) error {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return fmt.Errorf("transport is closed")
	}
	t.mu.Unlock()

	// Ensure JSONRPC version is set
	msg.JSONRPC = "2.0"

	// Serialize message
	data, err := json.Marshal(msg)
	if err != nil {
		return fmt.Errorf("failed to marshal message: %w", err)
	}

	// Create request with timeout
	ctx := caller
	budget := rpcBudgetFrom(caller)
	if budget == nil {
		budget = newRPCBudget(caller, t.timeout)
		defer budget.close()
		ctx = budget
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(t.ctx, cancel)
	defer stop()

	req, err := http.NewRequestWithContext(ctx, "POST", address, bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("failed to create request: %w", sanitizeHTTPError(err))
	}

	// Set headers
	req.Header.Set("Content-Type", "application/json")
	// Streamable HTTP: advertise BOTH response shapes. Many modern MCP servers
	// (e.g. Z.AI web_search_prime) 400 without the event-stream accept and reply
	// as SSE. Set before custom headers so a config Header can still override.
	req.Header.Set("Accept", "application/json, text/event-stream")
	for k, v := range t.headers {
		req.Header.Set(k, v)
	}
	if err := t.applyOAuth(ctx, req); err != nil {
		return err
	}
	t.mu.Lock()
	sid := t.sessionID
	version := t.protocolVersion
	t.mu.Unlock()
	if version == ModernProtocolVersion && msg.IsResponse() {
		return fmt.Errorf("modern MCP does not permit client JSON-RPC responses")
	}
	if sid != "" {
		req.Header.Set("Mcp-Session-Id", sid)
	}
	if version != "" {
		req.Header.Set("Mcp-Protocol-Version", version)
	}
	modern := requestModernVersion(msg)
	if modern {
		if err := t.applyModernHeaders(req, msg); err != nil {
			return err
		}
	}

	// Send request
	httpClient := *t.client
	httpClient.Timeout = 0 // the pausable RPC budget owns the deadline
	resp, err := httpClient.Do(req)
	if err != nil {
		if budget.Err() != nil {
			return budget.Err()
		}
		return fmt.Errorf("HTTP request failed: %w", sanitizeHTTPError(err))
	}
	defer func() { _ = resp.Body.Close() }()

	// Do not commit the assigned session until the response has passed status,
	// size, decoding and queue-capacity checks. A failed/malformed initialize
	// must not poison every subsequent request with an unusable session id.
	respSID := resp.Header.Get("Mcp-Session-Id")

	// Check status
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusAccepted {
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			return &AuthRequiredError{Status: resp.StatusCode}
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10)) // cap error body; it only feeds the message
		if modern {
			var response JSONRPCMessage
			if decodeRPC(body, &response) == nil && response.Error != nil {
				if response.ID != nil && !sameJSONRPCID(response.ID, msg.ID) {
					return fmt.Errorf("MCP HTTP error response has a mismatched request ID")
				}
				return &HTTPStatusError{Status: resp.StatusCode, RPC: response.Error}
			}
			return &HTTPStatusError{Status: resp.StatusCode}
		}
		return fmt.Errorf("HTTP error %d: %s", resp.StatusCode, string(body))
	}
	if msg.IsResponse() {
		// Responses to server requests are acknowledgements, not new RPCs.
		// Never route a response body into an unrelated same-numbered call.
		_, err := readLimitedHTTPBody(resp.Body, resp.ContentLength, maxHTTPResponseBodyBytes)
		return err
	}
	if modern {
		respSID = ""
	}

	if strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream") {
		return t.receivePOSTStream(ctx, resp.Body, resp.ContentLength, msg, respSID)
	}

	body, err := readLimitedHTTPBody(resp.Body, resp.ContentLength, maxHTTPResponseBodyBytes)
	if err != nil {
		return err
	}
	if len(bytes.TrimSpace(body)) == 0 {
		if modern && msg.Method == MethodDiscover {
			return errLegacyDiscoveryResponse
		}
		// Accepted with no body (e.g. a notification ack) — nothing to dispatch.
		logging.Debug("MCP HTTP message sent", "method", msg.Method, "id", msg.ID)
		return nil
	}

	// A non-streaming response is one JSON-RPC message.
	payloads := [][]byte{body}
	responses := make([]*JSONRPCMessage, 0, len(payloads))
	for _, p := range payloads {
		var response JSONRPCMessage
		if err := decodeRPC(p, &response); err != nil {
			return fmt.Errorf("failed to decode response: %w", err)
		}
		responses = append(responses, &response)
		response.budget = rpcBudgetFrom(ctx)
	}
	if len(responses) == 1 && responses[0].Error != nil {
		respSID = ""
	}
	if err := t.enqueueHTTPResponsesForSession(responses, respSID); err != nil {
		return err
	}

	logging.Debug("MCP HTTP message sent",
		"method", msg.Method,
		"id", msg.ID)

	return nil
}

// Deliver events as they arrive. Waiting for EOF deadlocks when the server
// keeps the SSE connection open after sending its response. Control events
// with empty data are valid and must not be decoded as JSON.
func (t *HTTPTransport) receivePOSTStream(ctx context.Context, body io.ReadCloser, contentLength int64, request *JSONRPCMessage, sessionID string) error {
	modern := requestModernVersion(request)
	listening := modern && request.Method == MethodSubscriptionsListen
	if contentLength > maxHTTPResponseBodyBytes && !listening {
		return fmt.Errorf("MCP HTTP response exceeds %d-byte limit", maxHTTPResponseBodyBytes)
	}
	limited := &io.LimitedReader{R: body, N: maxHTTPResponseBodyBytes + 1}
	decoder := newSSEDecoder(limited)
	if listening {
		decoder = newSSEDecoder(body)
	} // every event remains independently bounded
	lastID := ""
	retry := time.Second
	var resumedBody io.ReadCloser
	defer func() {
		if resumedBody != nil {
			resumedBody.Close()
		}
	}()
	for {
		event, err := decoder.Next()
		if !listening && limited.N <= 0 {
			return fmt.Errorf("MCP HTTP response exceeds %d-byte limit", maxHTTPResponseBodyBytes)
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				if request.IsRequest() {
					if lastID != "" && !modern {
						body.Close()
						if resumedBody != nil {
							resumedBody.Close()
						}
						resp, err := t.resumePOSTStream(ctx, lastID, sessionID, retry)
						if err != nil {
							return err
						}
						resumedBody = resp.Body
						limited.R = resumedBody
						decoder = newSSEDecoder(limited)
						continue
					}
					return fmt.Errorf("MCP SSE stream ended before its response: %w", io.ErrUnexpectedEOF)
				}
				return nil
			}
			return err
		}
		if event.HasRetry {
			retry = event.Retry
		}
		if len(event.Data) == 0 {
			if event.HasID {
				lastID = event.ID
			}
			continue
		}
		var response JSONRPCMessage
		if err := decodeRPC(event.Data, &response); err != nil {
			return fmt.Errorf("failed to decode SSE response: %w", err)
		}
		response.budget = rpcBudgetFrom(ctx)
		matching := response.IsResponse() && sameJSONRPCID(response.ID, request.ID)
		acceptedSession := ""
		if matching && response.Error == nil {
			acceptedSession = sessionID
		}
		if err := t.enqueueHTTPResponsesForSession([]*JSONRPCMessage{&response}, acceptedSession); err != nil {
			return err
		}
		if event.HasID {
			lastID = event.ID
		}
		if matching {
			return nil
		}
	}
}

func sameJSONRPCID(a, b any) bool {
	left, leftOK := rpcIDKey(a)
	right, rightOK := rpcIDKey(b)
	return leftOK && rightOK && left == right
}

func (t *HTTPTransport) commitSessionID(sessionID string) {
	if sessionID == "" {
		return
	}
	t.mu.Lock()
	t.sessionID = sessionID
	t.mu.Unlock()
}

func (t *HTTPTransport) enqueueHTTPResponses(responses []*JSONRPCMessage) error {
	return t.enqueueHTTPResponsesForSession(responses, "")
}

func (t *HTTPTransport) enqueueHTTPResponsesForSession(responses []*JSONRPCMessage, sessionID string) error {
	if len(responses) == 0 {
		return nil
	}

	// Serialize the capacity check and sends so concurrent HTTP requests cannot
	// each observe the same free slots. Receive only increases available space,
	// therefore every send below is guaranteed non-blocking once this check
	// succeeds. Streaming delivery applies this boundary to each complete event.
	t.recvMu.Lock()
	defer t.recvMu.Unlock()

	pending := len(t.recvChan)
	available := cap(t.recvChan) - pending
	if len(responses) > available {
		return fmt.Errorf(
			"MCP HTTP receive queue capacity exceeded: %d pending + %d new > %d limit",
			pending, len(responses), cap(t.recvChan),
		)
	}
	select {
	case <-t.ctx.Done():
		return t.ctx.Err()
	default:
	}
	// Publish only after validation, before a receiver can start its next request.
	t.commitSessionID(sessionID)
	for _, response := range responses {
		t.recvChan <- response
	}
	return nil
}

func readLimitedHTTPBody(body io.Reader, contentLength, maxBytes int64) ([]byte, error) {
	if maxBytes <= 0 {
		return nil, fmt.Errorf("MCP HTTP response limit must be positive")
	}
	if contentLength > maxBytes {
		return nil, fmt.Errorf("MCP HTTP response exceeds %d-byte limit", maxBytes)
	}

	data, err := io.ReadAll(io.LimitReader(body, maxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("failed to read response body: %w", err)
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("MCP HTTP response exceeds %d-byte limit", maxBytes)
	}
	return data, nil
}

// Receive receives a JSON-RPC message from the server.
func (t *HTTPTransport) Receive() (*JSONRPCMessage, error) {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return nil, io.EOF
	}
	t.mu.Unlock()

	select {
	case msg := <-t.recvChan:
		return msg, nil
	case err := <-t.errChan:
		return nil, err
	case <-t.ctx.Done():
		return nil, io.EOF
	}
}

// Close closes the HTTP transport.
func (t *HTTPTransport) Close() error {
	t.mu.Lock()

	if t.closed {
		t.mu.Unlock()
		return nil
	}
	t.closed = true
	t.cancel()
	done := t.notificationsDone
	t.mu.Unlock()
	if done != nil {
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			return fmt.Errorf("MCP notification stream did not stop within 2s")
		}
	}

	logging.Debug("MCP HTTP transport closed")
	return nil
}

// extractSSEPayloads pulls the JSON-RPC payloads out of an SSE body. Events are
// separated by blank lines; within an event the (possibly multiple) `data:`
// lines are concatenated with newlines. Non-data fields (event:, id:, retry:,
// comment lines) are ignored. Returns one entry per event that carried data.
func extractSSEPayloads(body []byte) [][]byte {
	var out [][]byte
	decoder := newSSEDecoder(bytes.NewReader(body))
	for {
		event, err := decoder.Next()
		if err != nil {
			break
		}
		if len(event.Data) > 0 {
			out = append(out, event.Data)
		}
	}
	return out
}
