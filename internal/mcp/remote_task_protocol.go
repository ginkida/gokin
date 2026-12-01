package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"time"
)

const tasksExtension = "io.modelcontextprotocol/tasks"

// A task is a flat object in the released 2026-07-28 extension, not the
// experimental 2025 task/result envelope.
type remoteTaskState struct {
	TaskID        string         `json:"taskId"`
	Status        string         `json:"status"`
	StatusMessage string         `json:"statusMessage,omitempty"`
	CreatedAt     string         `json:"createdAt"`
	LastUpdatedAt string         `json:"lastUpdatedAt"`
	TTL           *int64         `json:"ttlMs"`
	PollInterval  *int64         `json:"pollIntervalMs,omitempty"`
	Result        map[string]any `json:"result,omitempty"`
	Failure       *Error         `json:"error,omitempty"`
	Inputs        map[string]any `json:"-"` // never persist human input requests
}

func parseRemoteTask(object map[string]any, detailed bool) (remoteTaskState, error) {
	var task remoteTaskState
	data, err := json.Marshal(object)
	if err != nil || len(data) > 8<<20 {
		return task, fmt.Errorf("invalid or excessive MCP task state")
	}
	// Preserve exact JSON numbers, including numbers in the final result.
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if decoder.Decode(&task) != nil || !validRemoteTaskID(task.TaskID) {
		return task, fmt.Errorf("invalid MCP task identifier or state")
	}
	if _, err := time.Parse(time.RFC3339Nano, task.CreatedAt); err != nil {
		return task, fmt.Errorf("invalid MCP task creation time")
	}
	if _, err := time.Parse(time.RFC3339Nano, task.LastUpdatedAt); err != nil {
		return task, fmt.Errorf("invalid MCP task update time")
	}
	if _, exists := object["ttlMs"]; !exists || task.TTL != nil && (*task.TTL < 0 || *task.TTL > 9007199254740991) || task.PollInterval != nil && (*task.PollInterval < 0 || *task.PollInterval > 9007199254740991) {
		return task, fmt.Errorf("invalid MCP task lifetime or polling interval")
	}
	switch task.Status {
	case "working", "cancelled":
	case "input_required":
		if detailed {
			inputs, ok := object["inputRequests"].(map[string]any)
			if !ok || len(inputs) == 0 || len(inputs) > 16 {
				return task, fmt.Errorf("invalid MCP task input requests")
			}
			task.Inputs = inputs
		}
	case "completed":
		if detailed && task.Result == nil {
			return task, fmt.Errorf("completed MCP task lacks its result")
		}
		if detailed {
			if kind, exists := task.Result["resultType"]; exists && kind != "complete" {
				return task, fmt.Errorf("completed MCP task contains an unfinished result")
			}
			if _, ok := task.Result["content"].([]any); !ok {
				return task, fmt.Errorf("completed MCP tool task lacks valid content")
			}
			if value, exists := task.Result["isError"]; exists {
				if _, ok := value.(bool); !ok {
					return task, fmt.Errorf("invalid MCP tool task error indicator")
				}
			}
		}
	case "failed":
		if detailed {
			failure, ok := object["error"].(map[string]any)
			if !ok || failure["code"] == nil || failure["message"] == nil || task.Failure == nil {
				return task, fmt.Errorf("failed MCP task lacks its RPC error")
			}
		}
	default:
		return task, fmt.Errorf("unknown MCP task status")
	}
	return task, nil
}

func validRemoteTaskID(id string) bool {
	if id == "" || len(id) > 128 {
		return false
	}
	for _, char := range id {
		if char < 0x21 || char > 0x7e {
			return false
		}
	}
	return true
}

func (task remoteTaskState) terminal() bool {
	return task.Status == "completed" || task.Status == "failed" || task.Status == "cancelled"
}

func (task remoteTaskState) pollDelay() time.Duration {
	if task.PollInterval == nil {
		return time.Second
	}
	if *task.PollInterval < 100 {
		return 100 * time.Millisecond
	}
	if *task.PollInterval > math.MaxInt64/int64(time.Millisecond) {
		return time.Duration(math.MaxInt64)
	}
	return time.Duration(*task.PollInterval) * time.Millisecond
}

type taskRequestKey struct{}
type taskInputContextKey struct{}
type taskRequestScope struct {
	owner, authentication string
	foreground            bool
}

func (c *Client) taskAuthenticationBinding(ctx context.Context) (string, error) {
	c.mu.RLock()
	transport := c.transport
	c.mu.RUnlock()
	if httpTransport, ok := transport.(*HTTPTransport); ok && httpTransport.oauth != nil && !hasAuthorization(httpTransport.headers) {
		return httpTransport.oauth.LoginBinding(ctx)
	}
	return "static", nil
}

func (c *Client) tasksSupported() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.protocolVersion != ModernProtocolVersion || c.serverInfo == nil || c.serverInfo.Capabilities == nil {
		return false
	}
	capability, exists := c.serverInfo.Capabilities.Extensions[tasksExtension]
	settings, object := capability.(map[string]any)
	return exists && object && len(settings) == 0
}

func taskCapabilityEnabled(ctx context.Context) bool {
	scope, ok := ctx.Value(taskRequestKey{}).(taskRequestScope)
	return ok && scope.owner != ""
}

func (c *Client) getRemoteTask(ctx context.Context, id string) (remoteTaskState, error) {
	response, err := c.request(ctx, "tasks/get", map[string]any{"taskId": id})
	if err != nil {
		return remoteTaskState{}, err
	}
	object, err := jsonObject(response.Result)
	if err != nil || object["resultType"] != "complete" {
		return remoteTaskState{}, fmt.Errorf("invalid MCP tasks/get result")
	}
	task, err := parseRemoteTask(object, true)
	if err == nil && task.TaskID != id {
		err = fmt.Errorf("MCP task response identifies another task")
	}
	return task, err
}

func (c *Client) taskAcknowledgement(ctx context.Context, method string, params map[string]any) error {
	response, err := c.request(ctx, method, params)
	if err != nil {
		return err
	}
	object, err := jsonObject(response.Result)
	if err != nil || object["resultType"] != "complete" {
		return fmt.Errorf("invalid MCP task acknowledgement")
	}
	return nil
}
