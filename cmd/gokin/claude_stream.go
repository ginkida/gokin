package main

import (
	"encoding/json"
	"fmt"
	"io"
	"sync"

	"github.com/google/uuid"
	"gokin/internal/app"
)

// claudeStreamWriter projects the existing execution result into the Agent SDK
// protocol. Model/history frames pass through unchanged; terminal cost and
// sequence numbers belong to the connection. Native early failures retain a
// fallback projection.
type claudeStreamWriter struct {
	mu                     sync.Mutex
	out                    io.Writer
	model, cwd, permission string
	tools                  []string
	initialized            bool
	resultSessionID        string
	totalCostUSD           float64
	resultIndex            uint64
}

func (w *claudeStreamWriter) Write(data []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	var frame struct {
		Type      string `json:"type"`
		SessionID string `json:"session_id"`
	}
	if err := json.Unmarshal(data, &frame); err != nil {
		return 0, fmt.Errorf("invalid SDK output frame: %w", err)
	}
	if frame.Type == "control_response" || frame.Type == "control_request" || frame.Type == "control_cancel_request" {
		return w.out.Write(data)
	}
	var canonical map[string]any
	if err := json.Unmarshal(data, &canonical); err != nil {
		return 0, err
	}
	switch frame.Type {
	case "system":
		if canonical["subtype"] == "init" {
			if w.initialized {
				return len(data), nil
			}
			w.initialized = true
		}
		return w.out.Write(data)
	case "assistant", "user", "stream_event", "tool_progress":
		return w.out.Write(data)
	}
	if frame.Type == "result" && frame.SessionID != "" && w.resultSessionID != frame.SessionID {
		w.resultSessionID = frame.SessionID
		w.totalCostUSD = 0
	}
	if frame.Type == "result" && canonical["subtype"] != nil {
		cost, _ := canonical["total_cost_usd"].(float64)
		if _, accounted := canonical["modelUsage"]; accounted {
			w.totalCostUSD = cost
		} else {
			w.totalCostUSD += cost
		}
		canonical["total_cost_usd"] = w.totalCostUSD
		canonical["result_index"] = w.resultIndex
		w.resultIndex++
		if err := json.NewEncoder(w.out).Encode(canonical); err != nil {
			return 0, err
		}
		return len(data), nil
	}
	if frame.Type != "result" {
		return len(data), nil
	}
	var result app.HeadlessResult
	if err := json.Unmarshal(data, &result); err != nil {
		return 0, err
	}
	encode := json.NewEncoder(w.out).Encode
	if !w.initialized {
		if err := encode(map[string]any{"type": "system", "subtype": "init", "uuid": uuid.NewString(), "session_id": result.SessionID, "cwd": w.cwd, "tools": w.tools, "model": w.model, "permissionMode": w.permission, "mcp_servers": []any{}, "slash_commands": []string{}, "agents": []string{}, "skills": []string{}, "plugins": []any{}, "apiKeySource": "gokin-config", "output_style": "default", "claude_code_version": version}); err != nil {
			return 0, err
		}
		w.initialized = true
	}
	usage := map[string]any{"input_tokens": result.Usage.InputTokens, "output_tokens": result.Usage.OutputTokens, "cache_read_input_tokens": result.Usage.CacheReadInputTokens, "cache_creation_input_tokens": 0}
	if result.Result != "" {
		if err := encode(map[string]any{"type": "assistant", "uuid": uuid.NewString(), "session_id": result.SessionID, "parent_tool_use_id": nil, "message": map[string]any{"id": "msg_" + uuid.NewString(), "type": "message", "role": "assistant", "model": w.model, "content": []any{map[string]any{"type": "text", "text": result.Result}}, "stop_reason": "end_turn", "stop_sequence": nil, "usage": usage}}); err != nil {
			return 0, err
		}
	}
	w.totalCostUSD += result.Cost.EstimatedUSD
	failed := result.Status != "success"
	subtype := "success"
	if failed {
		subtype = "error_during_execution"
	}
	envelope := map[string]any{"type": "result", "subtype": subtype, "uuid": uuid.NewString(), "session_id": result.SessionID, "is_error": failed, "result": result.Result, "duration_ms": result.DurationMS, "duration_api_ms": 0, "num_turns": result.Usage.ModelRounds, "total_cost_usd": w.totalCostUSD, "usage": usage, "modelUsage": map[string]any{}, "permission_denials": result.PermissionDenials, "stop_reason": "end_turn", "gokin": result}
	envelope["result_index"] = w.resultIndex
	w.resultIndex++
	if result.StructuredOutput != nil {
		envelope["structured_output"] = *result.StructuredOutput
	}
	if result.Error != nil {
		envelope["errors"] = []string{result.Error.Message}
	}
	if err := encode(envelope); err != nil {
		return 0, err
	}
	return len(data), nil
}
