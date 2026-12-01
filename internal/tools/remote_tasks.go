package tools

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// RemoteTaskRunner tracks work owned by a remote service. A successful Cancel
// only acknowledges the request; Completed becomes true after a terminal state
// and its result have actually been observed.
type RemoteTaskRunner interface {
	ListRemoteTasks() []RemoteTaskInfo
	RemoteTask(string) (RemoteTaskInfo, bool)
	WaitRemoteTask(context.Context, string) (RemoteTaskInfo, error)
	CancelRemoteTask(context.Context, string) error
}

// RemoteTaskInputController is intentionally absent from model-facing task
// tools. Retrying human input is an explicit interactive command.
type RemoteTaskInputController interface {
	ResumeRemoteTaskInput(context.Context, string) error
}

type RemoteTaskInfo struct {
	ID              string `json:"task_id"`
	Server          string `json:"server"`
	Tool            string `json:"tool"`
	Status          string `json:"status"`
	StatusMessage   string `json:"status_message,omitempty"`
	Completed       bool   `json:"completed"`
	CancelRequested bool   `json:"cancel_requested,omitempty"`
	InputActive     bool   `json:"input_active,omitempty"`
	InputRecovery   bool   `json:"input_recovery,omitempty"`
	Observation     string `json:"observation,omitempty"`
	Output          string `json:"output,omitempty"`
	Error           string `json:"error,omitempty"`
}

func RemoteTaskResult(info RemoteTaskInfo) ToolResult {
	return remoteTaskResultPage(info, 0)
}

func remoteTaskResultPage(info RemoteTaskInfo, offset int64) ToolResult {
	total := int64(len(info.Output))
	if offset < 0 {
		offset = 0
	}
	if offset > total {
		offset = total
	}
	end := offset + maxTaskOutputReadBytes
	if end > total {
		end = total
	}
	info.Output = info.Output[offset:end]
	text := fmt.Sprintf("MCP task: %s\nServer: %s\nTool: %s\nStatus: %s\nCompleted: %t", info.ID, info.Server, info.Tool, info.Status, info.Completed)
	if info.StatusMessage != "" {
		text += "\nServer status: " + info.StatusMessage
	}
	if info.CancelRequested {
		text += "\nCancellation requested; the remote service may still finish the work."
	}
	if info.Observation != "" {
		text += "\nObservation: " + info.Observation
	}
	if info.InputActive {
		text += "\nWaiting for the current input interaction."
	} else if info.InputRecovery {
		text += "\nUse /tasks input " + info.ID + " to review the pending request again."
	}
	if info.Output != "" {
		text += "\n\nOutput:\n" + info.Output
	}
	if info.Error != "" {
		text += "\nError: " + info.Error
	}
	if end < total {
		text += fmt.Sprintf("\nMore output available: task_output task_id=%s offset=%d", info.ID, end)
	}
	return NewSuccessResultWithData(text, map[string]any{
		"task_id": info.ID, "server": info.Server, "tool": info.Tool, "status": info.Status, "completed": info.Completed,
		"status_message": info.StatusMessage,
		"running":        !info.Completed, "background": !info.Completed,
		"cancel_requested": info.CancelRequested, "observation": info.Observation, "output": info.Output, "error": info.Error,
		"input_active": info.InputActive, "input_recovery": info.InputRecovery,
		"offset": offset, "next_offset": end, "total_bytes": total,
	})
}

func getRemoteTaskOutput(ctx context.Context, runner RemoteTaskRunner, id string, block bool, timeout time.Duration, offset int64) (ToolResult, error) {
	info, ok := runner.RemoteTask(id)
	if !ok {
		return NewErrorResult("remote task not found"), nil
	}
	if block && !info.Completed {
		wait, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		latest, err := runner.WaitRemoteTask(wait, id)
		if err == nil {
			info = latest
		} else if latest.ID != "" {
			info = latest
			info.Observation = "Stopped waiting; the remote task continues. " + info.Observation
		}
	}
	return remoteTaskResultPage(info, offset), nil
}

func cancelRemoteTask(ctx context.Context, runner RemoteTaskRunner, id string) (ToolResult, error) {
	if err := runner.CancelRemoteTask(ctx, id); err != nil {
		return NewErrorResult(err.Error()), nil
	}
	info, _ := runner.RemoteTask(id)
	return RemoteTaskResult(info), nil
}

func remoteOwnsTask(runner RemoteTaskRunner, id string) bool {
	if runner == nil || !strings.HasPrefix(id, "mcp_") {
		return false
	}
	_, ok := runner.RemoteTask(id)
	return ok
}
