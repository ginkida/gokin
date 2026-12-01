package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"gokin/internal/tools"
)

// Polling and explicit input recovery share one terminal-state transition.
// A delayed poll cannot replace a newer snapshot or undo a terminal result.
func (r *TaskRuntime) fetchTaskState(ctx context.Context, client *Client, snapshot remoteTaskRecord) (remoteTaskState, uint64, error) {
	r.mu.Lock()
	record := r.tasks[snapshot.Info.ID]
	if record == nil {
		r.mu.Unlock()
		return remoteTaskState{}, 0, fmt.Errorf("MCP task not found")
	}
	record.querySequence++
	sequence := record.querySequence
	r.mu.Unlock()
	state, err := client.getRemoteTask(ctx, snapshot.State.TaskID)
	return state, sequence, err
}

func (r *TaskRuntime) observeTaskState(id string, state remoteTaskState, sequence uint64) (remoteTaskState, tools.RemoteTaskInfo, error) {
	r.mu.Lock()
	record := r.tasks[id]
	if record == nil {
		r.mu.Unlock()
		return state, tools.RemoteTaskInfo{}, fmt.Errorf("MCP task not found")
	}
	created, _ := time.Parse(time.RFC3339Nano, state.CreatedAt)
	original, _ := time.Parse(time.RFC3339Nano, record.State.CreatedAt)
	if state.TaskID != record.State.TaskID || !created.Equal(original) {
		record.Info.Observation = "Remote task identity changed; original outcome unknown."
		_ = r.persistLocked(record)
		info, current := record.Info, record.State
		r.mu.Unlock()
		return current, info, fmt.Errorf("remote task identity changed")
	}
	updated, _ := time.Parse(time.RFC3339Nano, state.LastUpdatedAt)
	previous, _ := time.Parse(time.RFC3339Nano, record.State.LastUpdatedAt)
	if record.Info.Completed || updated.Before(previous) || sequence < record.observedSequence && !state.terminal() {
		current, info := record.State, record.Info
		r.mu.Unlock()
		return current, info, nil
	}
	record.observedSequence = max(record.observedSequence, sequence)
	if record.inputCancel != nil && !record.inputSubmitted && len(record.inputKeys) > 0 && (state.Status != "input_required" || !taskInputsStillPending(record.inputKeys, state.Inputs)) {
		record.inputCancel()
	}
	record.State = state
	record.Info.Status = state.Status
	record.Info.StatusMessage = state.StatusMessage
	if len(record.Info.StatusMessage) > 4096 {
		record.Info.StatusMessage = fmt.Sprintf("%.1024s…", record.Info.StatusMessage)
	}
	record.Info.Observation = ""
	record.Info.InputRecovery = state.Status == "input_required" && record.inputCancel == nil && !hasUnansweredTaskInputs(record.Answered, state.Inputs)
	if record.Info.InputRecovery {
		record.Info.Observation = "Input is still pending. Use /tasks input " + id + " to review and answer again."
	}
	if record.Info.CancelRequested && !state.terminal() {
		record.Info.Observation = "Cancellation requested; waiting for the remote service to confirm its final state."
	}
	if state.terminal() {
		record.Info.Completed = true
		record.Info.InputRecovery = false
		if state.Failure != nil {
			record.Info.Error = state.Failure.Message
			if raw, err := json.Marshal(state.Failure); err == nil {
				record.Info.Output = string(raw)
			}
		}
		if state.Status == "completed" {
			data, _ := json.Marshal(state.Result)
			var result CallToolResult
			if json.Unmarshal(data, &result) == nil {
				record.Info.Output = formatContentBlocks(result.Content)
				if structured, ok := state.Result["structuredContent"]; ok {
					if raw, err := json.Marshal(structured); err == nil {
						if len(result.Content) == 0 {
							record.Info.Output = string(raw)
						} else {
							record.Info.Output += "\n\nStructured content:\n" + string(raw)
						}
					}
				}
				if result.IsError {
					record.Info.Error = record.Info.Output
				}
			}
		}
		if len(record.Info.Error) > 4096 {
			record.Info.Error = fmt.Sprintf("%.1024s… (read task_output pages for details)", record.Info.Error)
		}
	}
	if err := r.persistLocked(record); err != nil {
		record.Info.Observation = "Latest task state could not be persisted; keep this process open to retain it."
	}
	info := record.Info
	notify := info.Completed && !record.foreground
	r.mu.Unlock()
	if notify && r.complete != nil {
		r.complete(info)
	}
	return state, info, nil
}
