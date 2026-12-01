package hooks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/charmbracelet/x/ansi"
)

func interpretWorktreeCreate(result Result, stdout string, exitCode int) Result {
	result.Output = ""
	if result.Error != nil || exitCode != 0 {
		return result
	}
	stdout = strings.TrimSpace(ansi.Strip(stdout))
	if index := strings.LastIndexByte(stdout, '\n'); index >= 0 {
		stdout = strings.TrimSpace(stdout[index+1:])
	}
	if stdout == "" || strings.ContainsAny(stdout, "\r\x00") {
		result.Error = fmt.Errorf("WorktreeCreate did not return a directory path")
		return result
	}
	result.WorktreePath = stdout
	return result
}

func worktreePathFromHookOutput(body []byte) (string, error) {
	var response, specific map[string]json.RawMessage
	var event, path string
	if json.Unmarshal(body, &response) != nil || json.Unmarshal(response["hookSpecificOutput"], &specific) != nil ||
		json.Unmarshal(specific["hookEventName"], &event) != nil || event != "WorktreeCreate" {
		return "", fmt.Errorf("WorktreeCreate hook must return hookSpecificOutput for WorktreeCreate")
	}
	if string(response["async"]) == "true" {
		return "", fmt.Errorf("WorktreeCreate hook must return its path synchronously")
	}
	if !validHookOutputFields(response, []string{"stopReason", "decision", "reason", "systemMessage", "terminalSequence"}, []string{"continue", "suppressOutput"}) {
		return "", fmt.Errorf("invalid WorktreeCreate hook response fields")
	}
	if raw, present := response["decision"]; present {
		var decision string
		if json.Unmarshal(raw, &decision) != nil || (decision != "approve" && decision != "block") {
			return "", fmt.Errorf("invalid WorktreeCreate hook decision")
		}
	}
	if json.Unmarshal(specific["worktreePath"], &path) != nil || strings.TrimSpace(path) == "" || strings.ContainsAny(path, "\r\n\x00") {
		return "", fmt.Errorf("WorktreeCreate hook did not return a directory path")
	}
	return path, nil
}

// RemoveWorktree signals whether a handler ran. The caller checks the actual
// directory afterwards, since a handler can remove it and still report failure.
func (m *Manager) RemoveWorktree(ctx context.Context, cwd, path string) (bool, error) {
	hctx := NewContext("", nil, cwd)
	hctx.WorktreePath = path
	results := m.RunScoped(ctx, WorktreeRemove, hctx)
	ran := false
	var err error
	for _, result := range results {
		if result.skipped {
			continue
		}
		ran = true
		err = errors.Join(err, result.Error)
	}
	return ran, errors.Join(err, ctx.Err())
}

// CreateWorktree runs the configured synchronous handlers. An empty path
// with no error means no handler claimed creation.
func (m *Manager) CreateWorktree(ctx context.Context, cwd, name string) (string, error) {
	if m == nil {
		return "", nil
	}
	hctx := NewContext("", nil, cwd)
	hctx.WorktreeName = name
	var path string
	results := m.RunScoped(ctx, WorktreeCreate, hctx)
	if err := CheckSDKHookResultsCurrent(results); err != nil {
		return "", err
	}
	for _, result := range results {
		if result.Error != nil {
			return "", result.Error
		}
		if result.WorktreePath == "" {
			continue
		}
		if path != "" && path != result.WorktreePath {
			return "", fmt.Errorf("WorktreeCreate handlers returned different directories")
		}
		path = result.WorktreePath
	}
	return path, ctx.Err()
}
