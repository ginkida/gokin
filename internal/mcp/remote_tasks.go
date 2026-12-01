package mcp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"gokin/internal/fileutil"
	"gokin/internal/tools"
)

// TaskPolicy is application authority, never supplied by an MCP server or
// tool arguments. Empty ownership disables task creation for this invocation.
type TaskPolicy func(context.Context) (sessionID string, interactive bool)

// TaskRuntime keeps remote work separate from foreground request deadlines.
// Shutdown stops observation, not the remote work. Its journal contains no
// tool arguments, authentication configuration, requestState, or form answers.
type TaskRuntime struct {
	manager      *Manager
	root         string
	policy       TaskPolicy
	waitForTasks bool
	complete     func(tools.RemoteTaskInfo)
	ctx          context.Context
	cancel       context.CancelFunc
	mu           sync.Mutex
	owners       map[string]*os.File // descriptor leases prevent two monitors/writers
	tasks        map[string]*remoteTaskRecord
	closed       bool
	reserved     int
	inputActive  int
	wg           sync.WaitGroup
	stopDone     chan struct{}
}

type remoteTaskRecord struct {
	Version          int                  `json:"version"`
	Owner            string               `json:"owner"`
	Fingerprint      string               `json:"fingerprint"`
	Authentication   string               `json:"authentication"`
	Info             tools.RemoteTaskInfo `json:"info"`
	State            remoteTaskState      `json:"state"`
	Answered         map[string]bool      `json:"answered,omitempty"` // hashes only, no answers
	wake             chan struct{}
	inputCancel      context.CancelFunc
	inputKeys        map[string]string
	inputSubmitted   bool
	querySequence    uint64
	observedSequence uint64
	foreground       bool // transient: only the creating call can own delivery
}

// ConfigureTasks enables tasks only after a private durable store and an
// application ownership policy are available. Standalone clients stay opt-out.
func (m *Manager) ConfigureTasks(ctx context.Context, root string, policy TaskPolicy, complete func(tools.RemoteTaskInfo)) error {
	if root == "" || policy == nil {
		return fmt.Errorf("MCP task storage and ownership are required")
	}
	waitForTasks, err := taskWaitPolicyFromEnvironment()
	if err != nil {
		return err
	}
	if err := fileutil.EnsurePrivateDir(root); err != nil {
		return err
	}
	lifetime, cancel := context.WithCancel(ctx)
	runtime := &TaskRuntime{manager: m, root: root, policy: policy, waitForTasks: waitForTasks, complete: complete, ctx: lifetime, cancel: cancel, owners: map[string]*os.File{}, tasks: map[string]*remoteTaskRecord{}, stopDone: make(chan struct{})}
	m.mu.Lock()
	if m.closed || m.taskRuntime != nil {
		m.mu.Unlock()
		cancel()
		return fmt.Errorf("MCP task runtime already configured or shut down")
	}
	m.taskRuntime = runtime
	for _, client := range m.clients {
		client.mu.Lock()
		client.taskRuntime = runtime
		client.mu.Unlock()
	}
	m.mu.Unlock()
	return nil
}

func (m *Manager) TaskRuntime() *TaskRuntime {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.taskRuntime
}

func taskFingerprint(cfg *ServerConfig) string {
	// Only the digest leaves memory. Include private plugin provenance as well
	// as transport authority: a reused name alone never grants task access.
	data, _ := json.Marshal(struct {
		Name, Transport, Command, WorkDir, URL, Plugin, Permission, Prefix string
		Args, Allowed                                                      []string
		Env, Headers                                                       map[string]string
		Timeout                                                            time.Duration
		OAuth                                                              any
		Literal                                                            bool
		SDK                                                                string `json:",omitempty"`
	}{cfg.Name, cfg.Transport, cfg.Command, cfg.WorkDir, cfg.URL, cfg.pluginFingerprint, cfg.PermissionLevel, cfg.ToolPrefix, cfg.Args, cfg.AllowedTools, cfg.Env, cfg.Headers, cfg.Timeout, cfg.OAuth, cfg.literalEnv, sdkConfigIdentity(cfg)})
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:])
}

func (r *TaskRuntime) ownerDir(owner string) string {
	digest := sha256.Sum256([]byte(owner))
	return filepath.Join(r.root, hex.EncodeToString(digest[:]))
}

func (r *TaskRuntime) prepareCall(ctx context.Context) string {
	owner, allowed := r.policy(ctx)
	if !allowed || owner == "" || ctx.Err() != nil {
		return ""
	}
	if err := r.Resume(owner); err != nil {
		return ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || len(r.tasks)+r.reserved >= 4096 {
		return ""
	}
	r.reserved++
	r.wg.Add(1)
	return owner
}

func (r *TaskRuntime) finishCall() { r.mu.Lock(); r.reserved--; r.mu.Unlock(); r.wg.Done() }

// Resume restores exactly this conversation, not journals from a fork or a
// newly-created session. Tasks already monitored in this process stay alive.
func (r *TaskRuntime) Resume(owner string) error {
	if owner == "" || len(owner) > 4096 {
		return fmt.Errorf("invalid MCP task owner")
	}
	r.mu.Lock()
	var completed []tools.RemoteTaskInfo
	defer func() {
		r.mu.Unlock()
		// Completion notices are at-least-once on original-session resume.
		// The previous process may have exited before its queued notice was
		// consumed. Re-deliver a reference, never re-execute the tool.
		if r.complete != nil {
			for _, info := range completed {
				r.complete(info)
			}
		}
	}()
	if r.closed || r.ctx.Err() != nil {
		return fmt.Errorf("MCP task monitor is stopped")
	}
	if r.owners[owner] != nil {
		return nil
	}
	if len(r.owners) >= 128 {
		return fmt.Errorf("too many MCP task owners")
	}
	if err := fileutil.EnsurePrivateDir(r.root); err != nil {
		return err
	}
	dir := r.ownerDir(owner)
	if err := fileutil.EnsurePrivateDir(dir); err != nil {
		return err
	}
	lease, err := fileutil.OpenPrivateReadWrite(filepath.Join(dir, "monitor.lock"))
	if err != nil {
		return err
	}
	locked, err := tryLockTaskMonitor(lease)
	if err != nil || !locked {
		lease.Close()
		return fmt.Errorf("MCP tasks for this session are already monitored or cannot be locked")
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) > 4097 {
		lease.Close()
		return fmt.Errorf("MCP task journal cannot be loaded")
	}
	var loaded []*remoteTaskRecord
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		id := strings.TrimSuffix(entry.Name(), ".json")
		if !validLocalTaskID(id) {
			lease.Close()
			return fmt.Errorf("invalid MCP task journal entry")
		}
		data, err := fileutil.ReadPrivateFile(filepath.Join(dir, entry.Name()), 32<<20)
		if err != nil {
			lease.Close()
			return fmt.Errorf("MCP task journal is unreadable")
		}
		var record remoteTaskRecord
		decoder := json.NewDecoder(bytes.NewReader(data))
		decoder.UseNumber()
		if decoder.Decode(&record) != nil || record.Version != 1 || record.Owner != owner || record.Info.ID != id || record.Info.Server == "" || record.Info.Tool == "" || !validRemoteTaskID(record.State.TaskID) || len(record.Fingerprint) != 64 {
			lease.Close()
			return fmt.Errorf("invalid MCP task journal")
		}
		stateObject, _ := jsonObject(record.State)
		_, stateErr := parseRemoteTask(stateObject, record.Info.Completed)
		fingerprint, fingerprintErr := hex.DecodeString(record.Fingerprint)
		if stateErr != nil || fingerprintErr != nil || len(fingerprint) != 32 || record.Info.Status != record.State.Status || record.Info.Completed && !record.State.terminal() || len(record.Answered) > 4096 {
			lease.Close()
			return fmt.Errorf("inconsistent MCP task journal")
		}
		if record.Authentication != "static" {
			if digest, err := hex.DecodeString(record.Authentication); err != nil || len(digest) != 32 {
				lease.Close()
				return fmt.Errorf("invalid MCP task authentication binding")
			}
		}
		if _, duplicate := r.tasks[id]; duplicate {
			lease.Close()
			return fmt.Errorf("duplicate MCP task journal identifier")
		}
		if record.Answered == nil {
			record.Answered = map[string]bool{}
		}
		loaded = append(loaded, &record)
	}
	if len(r.tasks)+len(loaded)+r.reserved > 4096 {
		lease.Close()
		return fmt.Errorf("too many retained MCP tasks")
	}
	r.owners[owner] = lease
	for _, record := range loaded {
		r.tasks[record.Info.ID] = record
		if !record.Info.Completed {
			r.startLocked(record)
		} else {
			completed = append(completed, record.Info)
		}
	}
	return nil
}

func validLocalTaskID(id string) bool {
	if !strings.HasPrefix(id, "mcp_") {
		return false
	}
	parsed, err := uuid.Parse(strings.TrimPrefix(id, "mcp_"))
	return err == nil && id == "mcp_"+parsed.String()
}

func (r *TaskRuntime) persistLocked(record *remoteTaskRecord) error {
	dir := r.ownerDir(record.Owner)
	if err := fileutil.EnsurePrivateDir(r.root); err != nil {
		return err
	}
	if err := fileutil.EnsurePrivateDir(dir); err != nil {
		return err
	}
	path := filepath.Join(dir, record.Info.ID+".json")
	if err := fileutil.SecurePrivateFile(path); err != nil {
		return err
	}
	data, err := json.Marshal(record)
	if err != nil || len(data) > 32<<20 {
		return fmt.Errorf("MCP task journal exceeds storage bounds")
	}
	return fileutil.AtomicWrite(path, data, 0600)
}

func (r *TaskRuntime) adopt(ctx context.Context, owner string, client *Client, tool string, object map[string]any) (tools.RemoteTaskInfo, error) {
	state, err := parseRemoteTask(object, false)
	if err != nil {
		return tools.RemoteTaskInfo{}, fmt.Errorf("remote work may have started; invalid MCP task handle; do not repeat the original operation: %w", err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.owners[owner] == nil {
		return tools.RemoteTaskInfo{}, fmt.Errorf("remote MCP task %q was created but monitor is unavailable; do not repeat the original operation", state.TaskID)
	}
	for _, known := range r.tasks {
		if known.Owner == owner && known.Info.Server == client.serverName && known.State.TaskID == state.TaskID {
			return tools.RemoteTaskInfo{}, fmt.Errorf("server reused an existing MCP task identifier; do not repeat the original operation")
		}
	}
	if len(r.tasks) >= 4096 {
		return tools.RemoteTaskInfo{}, fmt.Errorf("remote MCP task %q was created but task capacity is exhausted; do not repeat the original operation", state.TaskID)
	}
	record := &remoteTaskRecord{Version: 1, Owner: owner, Fingerprint: client.taskBinding, State: state, Answered: map[string]bool{}, Info: tools.RemoteTaskInfo{ID: "mcp_" + uuid.NewString(), Server: client.serverName, Tool: tool, Status: state.Status}}
	scope, _ := ctx.Value(taskRequestKey{}).(taskRequestScope)
	record.Authentication = scope.authentication
	record.foreground = scope.foreground
	r.tasks[record.Info.ID] = record
	if r.closed {
		record.Info.Observation = "Observation stopped; resume this conversation to follow the remote task."
	}
	if err := r.persistLocked(record); err != nil {
		record.Info.Observation = "Task created, but durable storage failed. Keep this process open and inspect or cancel the task."
		// Retain the handle even when fsync fails. Never replay the mutation
		// or discard the only reference to remote work already in progress.
		if !r.closed {
			r.startLocked(record)
		}
		return record.Info, nil
	}
	if !r.closed {
		r.startLocked(record)
	}
	return record.Info, nil
}

func (r *TaskRuntime) startLocked(record *remoteTaskRecord) {
	record.wake = make(chan struct{}, 1)
	r.wg.Add(1)
	go func() { defer r.wg.Done(); r.monitor(record.Info.ID) }()
}

func (r *TaskRuntime) Stop() {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		<-r.stopDone
		return
	}
	r.closed = true
	r.cancel()
	r.mu.Unlock()
	r.wg.Wait()
	r.mu.Lock()
	for owner, lease := range r.owners {
		lease.Close()
		delete(r.owners, owner)
	}
	close(r.stopDone)
	r.mu.Unlock()
}

func (r *TaskRuntime) ListRemoteTasks() []tools.RemoteTaskInfo {
	r.mu.Lock()
	defer r.mu.Unlock()
	infos := make([]tools.RemoteTaskInfo, 0, len(r.tasks))
	for _, record := range r.tasks {
		info := record.Info
		info.InputActive = record.inputCancel != nil
		info.Output, info.Error = "", ""
		infos = append(infos, info)
	}
	sort.Slice(infos, func(i, j int) bool { return infos[i].ID < infos[j].ID })
	return infos
}

func (r *TaskRuntime) RemoteTask(id string) (tools.RemoteTaskInfo, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	record, ok := r.tasks[id]
	if !ok {
		return tools.RemoteTaskInfo{}, false
	}
	info := record.Info
	info.InputActive = record.inputCancel != nil
	return info, true
}

func (r *TaskRuntime) WaitRemoteTask(ctx context.Context, id string) (tools.RemoteTaskInfo, error) {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		info, ok := r.RemoteTask(id)
		if !ok {
			return info, fmt.Errorf("MCP task not found")
		}
		if info.Completed {
			return info, nil
		}
		select {
		case <-ctx.Done():
			return info, ctx.Err()
		case <-r.ctx.Done():
			return info, r.ctx.Err()
		case <-ticker.C:
		}
	}
}

func (r *TaskRuntime) clientFor(ctx context.Context, record remoteTaskRecord) (*Client, error) {
	r.manager.mu.RLock()
	cfg := r.manager.servers[record.Info.Server]
	client := r.manager.clients[record.Info.Server]
	closed := r.manager.closed
	valid := cfg != nil && !cfg.Paused && taskFingerprint(cfg) == record.Fingerprint
	r.manager.mu.RUnlock()
	if closed || !valid {
		return nil, fmt.Errorf("original MCP server configuration is unavailable or changed; remote outcome unknown")
	}
	if err := cfg.CheckReady(ctx); err != nil {
		return nil, err
	}
	if client == nil {
		if err := r.manager.connect(ctx, record.Info.Server, cfg); err != nil {
			return nil, err
		}
		r.manager.mu.RLock()
		client = r.manager.clients[record.Info.Server]
		r.manager.mu.RUnlock()
	}
	if client == nil || client.taskBinding != record.Fingerprint || !client.tasksSupported() {
		return nil, fmt.Errorf("original MCP task service is unavailable; remote outcome unknown")
	}
	authentication, err := client.taskAuthenticationBinding(ctx)
	if err != nil {
		return nil, err
	}
	if authentication != record.Authentication {
		return nil, fmt.Errorf("MCP sign-in changed; original remote task outcome unknown")
	}
	return client, nil
}

func taskMonitorContext(ctx context.Context, owner, authentication string) context.Context {
	return context.WithValue(ctx, taskRequestKey{}, taskRequestScope{owner: owner, authentication: authentication})
}

func (r *TaskRuntime) CancelRemoteTask(ctx context.Context, id string) error {
	r.mu.Lock()
	record := r.tasks[id]
	if record == nil {
		r.mu.Unlock()
		return fmt.Errorf("MCP task not found")
	}
	if r.closed {
		r.mu.Unlock()
		return fmt.Errorf("MCP task monitor is stopped")
	}
	if record.Info.Completed {
		r.mu.Unlock()
		return fmt.Errorf("MCP task already reached a terminal state")
	}
	copy := *record
	r.mu.Unlock()
	client, err := r.clientFor(ctx, copy)
	if err != nil {
		return err
	}
	// Write intent before the POST. A connection loss is ambiguous; we keep
	// polling, and never automatically replay the cancellation request.
	r.mu.Lock()
	record.Info.CancelRequested = true
	if record.inputCancel != nil {
		record.inputCancel()
	}
	record.Info.Observation = "Cancellation requested; waiting for the remote service to confirm its final state."
	if err := r.persistLocked(record); err != nil {
		// The handle is already known and cancellation was explicitly
		// requested. Local disk failure must not prevent stopping remote
		// work. Keep the intent in memory; no automatic cancel replay occurs.
		record.Info.Observation = "Cancellation was requested, but local intent could not be persisted. Keep the app open to follow remote confirmation."
	}
	r.mu.Unlock()
	err = client.taskAcknowledgement(taskMonitorContext(ctx, copy.Owner, copy.Authentication), "tasks/cancel", map[string]any{"taskId": copy.State.TaskID})
	r.mu.Lock()
	if err != nil && !record.Info.Completed {
		record.Info.Observation = "Cancellation delivery or acknowledgement could not be confirmed; remote outcome unknown."
		_ = r.persistLocked(record)
	}
	select {
	case record.wake <- struct{}{}:
	default:
	}
	r.mu.Unlock()
	return err
}

func (r *TaskRuntime) monitor(id string) {
	delay := time.Duration(0)
	for {
		r.mu.Lock()
		record := r.tasks[id]
		copy := *record
		wake := record.wake
		r.mu.Unlock()
		if copy.Info.Completed || r.ctx.Err() != nil {
			return
		}
		if delay > 0 {
			timer := time.NewTimer(delay)
			select {
			case <-r.ctx.Done():
				timer.Stop()
				return
			case <-wake:
				timer.Stop()
			case <-timer.C:
			}
		}
		ctx, cancel := context.WithTimeout(taskMonitorContext(r.ctx, copy.Owner, copy.Authentication), 30*time.Second)
		client, err := r.clientFor(ctx, copy)
		var state remoteTaskState
		var sequence uint64
		if err == nil {
			state, sequence, err = r.fetchTaskState(ctx, client, copy)
		}
		cancel()
		if r.ctx.Err() != nil {
			return
		}
		if err != nil {
			// Network, authorization and invalid/expired identifiers describe
			// observability, not a known failure of the original operation.
			r.mu.Lock()
			record.Info.Observation = "Remote outcome unknown; will retry observation. Check MCP connectivity, authentication and the original configuration."
			_ = r.persistLocked(record)
			r.mu.Unlock()
			delay = max(5*time.Second, copy.State.pollDelay())
			continue
		}
		state, info, err := r.observeTaskState(id, state, sequence)
		if err != nil {
			delay = max(5*time.Second, copy.State.pollDelay())
			continue
		}
		if info.Completed {
			return
		}

		if state.Status == "input_required" {
			r.fulfillTaskInput(client, id, state)
		}
		delay = state.pollDelay()
	}
}
