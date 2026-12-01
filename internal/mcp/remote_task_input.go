package mcp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sync"
	"time"
)

func taskInputDigest(key string, input any) string {
	raw, _ := json.Marshal(struct {
		Key   string
		Input any
	}{key, input})
	hash := sha256.Sum256(raw)
	return hex.EncodeToString(hash[:])
}

func hasUnansweredTaskInputs(answered map[string]bool, inputs map[string]any) bool {
	for key, input := range inputs {
		if !answered[taskInputDigest(key, input)] {
			return true
		}
	}
	return false
}

func taskInputsStillPending(keys map[string]string, inputs map[string]any) bool {
	for key, digest := range keys {
		input, ok := inputs[key]
		if !ok || taskInputDigest(key, input) != digest {
			return false
		}
	}
	return true
}

func (r *TaskRuntime) claimTaskInput(parent context.Context, id string) (remoteTaskRecord, context.Context, func(), error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || parent.Err() != nil {
		return remoteTaskRecord{}, nil, nil, fmt.Errorf("MCP input monitor is stopped")
	}
	record := r.tasks[id]
	if record == nil {
		return remoteTaskRecord{}, nil, nil, fmt.Errorf("MCP task not found")
	}
	if record.Info.Completed || record.Info.CancelRequested {
		return remoteTaskRecord{}, nil, nil, fmt.Errorf("MCP task is terminal or cancellation was requested")
	}
	if record.inputCancel != nil {
		return remoteTaskRecord{}, nil, nil, fmt.Errorf("MCP task input is already being handled")
	}
	if r.inputActive >= 16 {
		return remoteTaskRecord{}, nil, nil, fmt.Errorf("MCP input queue is full; retry when another interaction finishes")
	}
	ctx, cancel := context.WithCancel(context.WithValue(taskMonitorContext(parent, record.Owner, record.Authentication), taskInputContextKey{}, id))
	stop := context.AfterFunc(r.ctx, cancel)
	record.inputCancel = cancel
	record.inputKeys = nil
	record.inputSubmitted = false
	r.wg.Add(1)
	r.inputActive++
	var once sync.Once
	finish := func() {
		once.Do(func() {
			cancel()
			stop()
			r.mu.Lock()
			record.inputCancel = nil
			record.inputKeys = nil
			record.inputSubmitted = false
			record.Info.InputRecovery = !record.Info.Completed && !record.Info.CancelRequested && record.State.Status == "input_required" && !hasUnansweredTaskInputs(record.Answered, record.State.Inputs)
			if record.Info.InputRecovery {
				record.Info.Observation = "Input is still pending. Use /tasks input " + id + " to review and answer again."
			}
			_ = r.persistLocked(record)
			r.inputActive--
			r.mu.Unlock()
			r.wg.Done()
		})
	}
	return *record, ctx, finish, nil
}

func (r *TaskRuntime) fulfillTaskInput(client *Client, id string, state remoteTaskState) {
	owner, allowed := r.policy(r.ctx)
	r.mu.Lock()
	record := r.tasks[id]
	eligible := record != nil && record.Owner == owner && len(record.Answered) < 4096 && hasUnansweredTaskInputs(record.Answered, state.Inputs)
	r.mu.Unlock()
	if !allowed || !eligible {
		return
	}
	snapshot, ctx, finish, err := r.claimTaskInput(r.ctx, id)
	if err != nil {
		return
	}
	// Observation continues while a human interaction is queued or open, so
	// remote completion/withdrawal can expire that interaction promptly.
	go func() { defer finish(); _ = r.presentTaskInput(ctx, client, snapshot, state, false) }()
}

// ResumeRemoteTaskInput fetches fresh requests, asks the human again and sends
// one new response batch. It never reuses old answers or reissues tools/call.
func (r *TaskRuntime) ResumeRemoteTaskInput(ctx context.Context, id string) error {
	if !canElicitDuring(ctx, MethodToolsCall) {
		return fmt.Errorf("MCP input recovery requires the interactive main conversation")
	}
	owner, allowed := r.policy(ctx)
	if !allowed || owner == "" {
		return fmt.Errorf("MCP input recovery requires an interactive human display")
	}
	snapshot, inputCtx, finish, err := r.claimTaskInput(ctx, id)
	if err != nil {
		return err
	}
	defer finish()
	client, err := r.clientFor(inputCtx, snapshot)
	if err != nil {
		return err
	}
	state, sequence, err := r.fetchTaskState(inputCtx, client, snapshot)
	if err != nil {
		return err
	}
	state, info, err := r.observeTaskState(id, state, sequence)
	if err != nil {
		return err
	}
	if info.Completed {
		return nil
	}
	if state.Status != "input_required" {
		return fmt.Errorf("MCP task is not waiting for input (status: %s)", state.Status)
	}
	return r.presentTaskInput(inputCtx, client, snapshot, state, true)
}

func (r *TaskRuntime) presentTaskInput(ctx context.Context, client *Client, snapshot remoteTaskRecord, state remoteTaskState, manual bool) error {
	id := snapshot.Info.ID
	inputs := map[string]any{}
	keys := map[string]string{}
	r.mu.Lock()
	record := r.tasks[id]
	if ctx.Err() != nil || record.Info.CancelRequested || record.Info.Completed {
		r.mu.Unlock()
		return fmt.Errorf("MCP task input was cancelled")
	}
	for key, input := range state.Inputs {
		digest := taskInputDigest(key, input)
		if manual || !record.Answered[digest] {
			inputs[key] = input
			keys[key] = digest
		}
	}
	if len(inputs) == 0 {
		r.mu.Unlock()
		return nil
	}
	if record.State.Status != "input_required" || !taskInputsStillPending(keys, record.State.Inputs) {
		r.mu.Unlock()
		return fmt.Errorf("MCP task input changed before interaction")
	}
	newKeys := map[string]bool{}
	for _, digest := range keys {
		if !record.Answered[digest] {
			newKeys[digest] = true
		}
	}
	if len(record.Answered)+len(newKeys) > 4096 {
		r.mu.Unlock()
		return fmt.Errorf("MCP task input history limit reached")
	}
	for _, digest := range keys {
		record.Answered[digest] = true
	}
	record.inputKeys = keys
	record.Info.InputRecovery = false
	err := r.persistLocked(record)
	r.mu.Unlock()
	if err != nil {
		return fmt.Errorf("MCP input attempt cannot be persisted; no human input was requested")
	}
	budget := newRPCBudget(ctx, 30*time.Second)
	budget.canElicit = true
	defer budget.close()
	next, err := client.fulfillModernInput(budget, map[string]any{}, map[string]any{"inputRequests": inputs}, client.generation.Load())
	if err != nil {
		r.mu.Lock()
		if record.Info.Completed || record.State.Status != "input_required" {
			r.mu.Unlock()
			return nil
		}
		if err == errModernInputBusy {
			for digest := range newKeys {
				delete(record.Answered, digest)
			}
		}
		record.Info.Observation = "Task input was cancelled or unavailable; use /tasks input " + id + " to review it again."
		_ = r.persistLocked(record)
		r.mu.Unlock()
		return err
	}
	// Authority, owner and pending requests may change while the human waits.
	current, err := r.clientFor(ctx, snapshot)
	if err != nil {
		return err
	}
	if current != client {
		return fmt.Errorf("MCP connection changed during input")
	}
	r.mu.Lock()
	if record.Info.CancelRequested || record.Info.Completed || budget.Err() != nil || !taskInputsStillPending(keys, record.State.Inputs) {
		r.mu.Unlock()
		return fmt.Errorf("MCP input is no longer pending")
	}
	record.inputSubmitted = true
	r.mu.Unlock()
	err = client.taskAcknowledgement(budget, "tasks/update", map[string]any{"taskId": state.TaskID, "inputResponses": next["inputResponses"]})
	if err != nil {
		r.mu.Lock()
		if !record.Info.Completed {
			record.Info.Observation = "Task input delivery could not be confirmed. Answers will not be submitted again automatically."
			_ = r.persistLocked(record)
		}
		r.mu.Unlock()
		return fmt.Errorf("MCP task input delivery could not be confirmed; inspect the task before retrying")
	}
	select {
	case record.wake <- struct{}{}:
	default:
	}
	return nil
}
