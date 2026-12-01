package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"time"
)

// Capture the policy once, before publishing the runtime. A server cannot
// select the mode, and changes to the process environment cannot alter a call
// already in flight. Native configuration takes precedence over compatibility.
func taskWaitPolicyFromEnvironment() (bool, error) {
	switch mode := os.Getenv("GOKIN_MCP_TASK_MODE"); mode {
	case "foreground":
		return true, nil
	case "background":
		return false, nil
	case "":
		return os.Getenv("CLAUDE_CODE_MCP_AUTO_BACKGROUND_MS") == "0", nil
	default:
		return false, fmt.Errorf("GOKIN_MCP_TASK_MODE must be foreground or background")
	}
}

// A foreground tool returns the server's actual tool result, not its rendered
// task_output preview. Observation stays independent so a failed cancellation
// or interrupted waiter never loses the handle or replays tools/call.
func (r *TaskRuntime) waitForToolTask(ctx context.Context, id string) (*CallToolResult, error) {
	delivered := false
	defer func() { r.releaseForeground(id, delivered) }()
	info, err := r.WaitRemoteTask(ctx, id)
	if err != nil {
		message := "observation stopped; resume this conversation to inspect the task"
		if r.ctx.Err() == nil && ctx.Err() != nil {
			// The caller's context is already cancelled. Use the runtime's
			// bounded lifetime; clientFor still verifies config/login binding.
			cancelCtx, cancel := context.WithTimeout(r.ctx, 5*time.Second)
			cancelErr := r.CancelRemoteTask(cancelCtx, id)
			cancel()
			if latest, ok := r.RemoteTask(id); ok && latest.Completed {
				message = "the task has reached a terminal state; inspect task_output"
			} else if cancelErr != nil {
				message = "cancellation could not be confirmed; remote outcome unknown"
			} else {
				message = "cancellation requested; the remote service may still finish the work"
			}
		}
		return nil, fmt.Errorf("MCP task %s: %s; do not repeat the original operation: %w", id, message, err)
	}
	if info.Status != "completed" {
		delivered = true
		message := info.Error
		if message == "" {
			message = info.StatusMessage
		}
		return nil, fmt.Errorf("MCP task %s ended with status %s: %s; inspect task_output for details; do not repeat the original operation", id, info.Status, message)
	}
	r.mu.Lock()
	data, err := json.Marshal(r.tasks[id].State.Result)
	r.mu.Unlock()
	if err != nil {
		return nil, fmt.Errorf("MCP task %s result could not be decoded; inspect task_output; do not repeat the original operation: %w", id, err)
	}
	var result CallToolResult
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if err := decoder.Decode(&result); err != nil {
		return nil, fmt.Errorf("MCP task %s result could not be decoded; inspect task_output; do not repeat the original operation: %w", id, err)
	}
	delivered = true
	return &result, nil
}

func (r *TaskRuntime) releaseForeground(id string, delivered bool) {
	r.mu.Lock()
	record := r.tasks[id]
	record.foreground = false
	info := record.Info
	r.mu.Unlock()
	if !delivered && info.Completed && r.complete != nil {
		r.complete(info)
	}
}
