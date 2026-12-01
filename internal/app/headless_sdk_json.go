package app

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"google.golang.org/genai"

	"gokin/internal/chat"
	"gokin/internal/client"
	"gokin/internal/hooks"
	"gokin/internal/mcp"
	"gokin/internal/security"
	"gokin/internal/tools"
)

// sdkJSONPresenter consumes model/history events, rather than UI callbacks:
// UI callbacks do not retain call IDs or distinguish model text from notices.
type sdkJSONPresenter struct {
	*stdoutPresenter
	capabilities    []string
	mu              sync.Mutex
	encoder         *json.Encoder
	sessionID       string
	partial         bool
	hostState       bool
	writeErr        error
	apiDuration     time.Duration
	rootUsage       map[string]any
	redactor        *security.SecretRedactor
	rounds          map[string]*sdkMessageRound
	pending         map[string]sdkPendingCall
	pendingOrder    []string
	lastText        string
	toolName        func(string) string
	mcpServers      []mcp.SDKServerStatus
	agents          []string
	mainAgent       string
	outputStyle     string
	bindMessageUUID func(*genai.Content, string, int)
	bindAbortedUUID func(*genai.Content, string)
	delegated       *sdkDelegatedTranscript
	lineage         conversationLineage
	taskReport      *SDKTaskReport
}

type sdkUserMessageUUIDKey struct{}

type sdkMessageRound struct {
	text         bool
	bufferedText strings.Builder
	nextIndex    int
}
type sdkPendingCall struct {
	id, parent string
	result     json.RawMessage
}

func newSDKJSONPresenter(writer io.Writer, sessionID string, partial, hostState bool) *sdkJSONPresenter {
	return &sdkJSONPresenter{stdoutPresenter: newStdoutPresenter(io.Discard), encoder: json.NewEncoder(writer),
		sessionID: sessionID, partial: partial, hostState: hostState,
		rootUsage: sdkUsage(nil), redactor: security.NewSecretRedactor(), rounds: map[string]*sdkMessageRound{}, pending: map[string]sdkPendingCall{}}
}

func sdkParent(parent string) any {
	if parent == "" {
		return nil
	}
	return parent
}

func (p *sdkJSONPresenter) canonicalToolName(name string) string {
	if p.toolName != nil {
		return p.toolName(name)
	}
	return hooks.ClaudeToolName(name)
}

// Caller holds mu, including across encoding: delegated agents share stdout.
func (p *sdkJSONPresenter) emit(frame map[string]any) {
	if p.writeErr != nil {
		return
	}
	p.stampFrame(frame)
	p.writeErr = p.encoder.Encode(frame)
}

func (p *sdkJSONPresenter) stampFrame(frame map[string]any) {
	frame["session_id"] = p.sessionID
	if _, set := frame["uuid"]; !set {
		frame["uuid"] = uuid.NewString()
	}
	frame["timestamp"] = time.Now().UTC()
}

func (p *sdkJSONPresenter) emitTask(frame map[string]any) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.emit(p.redactor.RedactMap(frame))
}

func (p *sdkJSONPresenter) Initialize(cwd, model, permissionMode string, names []string, replay any) {
	p.mu.Lock()
	defer p.mu.Unlock()
	frame := map[string]any{"type": "system", "subtype": "init", "cwd": cwd, "model": model,
		"tools": names, "agents": append([]string{}, p.agents...), "mcp_servers": append([]mcp.SDKServerStatus{}, p.mcpServers...), "permissionMode": permissionMode}
	if p.outputStyle != "" {
		frame["output_style"] = p.outputStyle
	}
	if p.mainAgent != "" {
		frame["agent"] = p.mainAgent
	}
	if len(p.capabilities) > 0 {
		frame["capabilities"] = p.capabilities
	}
	p.emit(frame)
	if replay != nil {
		p.emit(map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": replay}, "parent_tool_use_id": nil})
	}
	if p.hostState {
		p.emit(map[string]any{"type": "system", "subtype": "session_state_changed", "state": "running", "sdk_host_only": true})
	}
}

func sdkUsage(response *client.Response) map[string]any {
	usage := map[string]any{"input_tokens": 0, "output_tokens": 0, "cache_creation_input_tokens": 0, "cache_read_input_tokens": 0}
	if response != nil {
		usage["input_tokens"], usage["output_tokens"] = max(0, response.InputTokens), max(0, response.OutputTokens)
		usage["cache_creation_input_tokens"], usage["cache_read_input_tokens"] = max(0, response.CacheCreationInputTokens), max(0, response.CacheReadInputTokens)
	}
	return usage
}

func sdkStopReason(response *client.Response) string {
	if response == nil {
		return "end_turn"
	}
	if len(response.FunctionCalls) > 0 {
		return "tool_use"
	}
	if response.FinishReason == genai.FinishReasonMaxTokens {
		return "max_tokens"
	}
	return "end_turn"
}

func (p *sdkJSONPresenter) stream(event client.MessageEvent, body map[string]any) {
	frame := map[string]any{"type": "stream_event", "event": body, "parent_tool_use_id": sdkParent(event.ParentToolUseID)}
	if event.AgentID != "" {
		frame["agent_id"] = event.AgentID
	}
	p.emit(frame)
}

func (p *sdkJSONPresenter) Observe(event client.MessageEvent) {
	p.mu.Lock()
	defer p.mu.Unlock()
	switch event.Kind {
	case "tool_result_metadata":
		key := event.ParentToolUseID + "\x00" + event.ID
		if pending, ok := p.pending[key]; ok {
			pending.result = event.ToolResult
			p.pending[key] = pending
		}
	case "start":
		if !p.partial {
			return
		}
		p.rounds[event.ID] = &sdkMessageRound{}
		p.stream(event, map[string]any{"type": "message_start", "message": map[string]any{
			"id": event.ID, "type": "message", "role": "assistant", "model": event.Model, "content": []any{}, "stop_reason": nil, "stop_sequence": nil, "usage": sdkUsage(nil)}})
	case "delta":
		if !p.partial || event.Text == "" {
			return
		}
		round := p.rounds[event.ID]
		if round == nil {
			return
		}
		// Redact a complete text block: secret material can span provider chunks.
		// SDK framing is available now; low-latency redaction remains separate work.
		round.bufferedText.WriteString(event.Text)
	case "end":
		p.apiDuration += event.Duration
		aborted := errors.Is(event.Err, context.Canceled)
		if event.Response != nil && event.AgentID == "" && event.ParentToolUseID == "" {
			usage := sdkUsage(event.Response)
			_, output, _ := resolveTurnTokenUsage(0, event.Response.OutputTokens, 0, 0, event.Response.Text+event.Response.Thinking)
			usage["output_tokens"] = output
			for key, count := range usage {
				p.rootUsage[key] = p.rootUsage[key].(int) + count.(int)
			}
		}
		if round := p.rounds[event.ID]; round != nil {
			if round.bufferedText.Len() > 0 {
				round.text = true
				round.nextIndex = 1
				p.stream(event, map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]any{"type": "text", "text": ""}})
				p.stream(event, map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "text_delta", "text": p.redactor.Redact(round.bufferedText.String())}})
			}
			if round.text {
				p.stream(event, map[string]any{"type": "content_block_stop", "index": 0})
			}
			if event.Response != nil && !aborted {
				for _, call := range event.Response.FunctionCalls {
					if call == nil {
						continue
					}
					index := round.nextIndex
					round.nextIndex++
					p.stream(event, map[string]any{"type": "content_block_start", "index": index, "content_block": map[string]any{"type": "tool_use", "id": call.ID, "name": p.canonicalToolName(call.Name), "input": map[string]any{}}})
					args := call.Args
					if args == nil {
						args = map[string]any{}
					}
					data, err := json.Marshal(p.redactor.RedactMap(args))
					if err != nil {
						p.writeErr = err
						break
					}
					p.stream(event, map[string]any{"type": "content_block_delta", "index": index, "delta": map[string]any{"type": "input_json_delta", "partial_json": string(data)}})
					p.stream(event, map[string]any{"type": "content_block_stop", "index": index})
				}
			}
			var stop any
			if !aborted {
				stop = sdkStopReason(event.Response)
			}
			p.stream(event, map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": stop, "stop_sequence": nil}, "usage": sdkUsage(event.Response)})
			p.stream(event, map[string]any{"type": "message_stop"})
			delete(p.rounds, event.ID)
		}
		if !aborted && event.Err != nil && event.Response != nil {
			event.Content = &genai.Content{Role: genai.RoleModel, Parts: client.ResponsePartsForHistory(event.Response)}
			p.content(event)
		}
	case "content", "aborted_content":
		p.content(event)
	}
}

func (p *sdkJSONPresenter) content(event client.MessageEvent) {
	if event.Content == nil {
		return
	}
	blocks := []any{}
	var ends []int
	var text strings.Builder
	for i, part := range event.Content.Parts {
		if part == nil || part.Thought {
			continue
		}
		previousCount := len(blocks)
		if part.FunctionCall != nil {
			call := part.FunctionCall
			args := call.Args
			if args == nil {
				args = map[string]any{}
			}
			blocks = append(blocks, map[string]any{"type": "tool_use", "id": call.ID, "name": p.canonicalToolName(call.Name), "input": p.redactor.RedactMap(args)})
			key := event.ParentToolUseID + "\x00" + call.ID
			if _, ok := p.pending[key]; !ok {
				p.pendingOrder = append(p.pendingOrder, key)
			}
			p.pending[key] = sdkPendingCall{id: call.ID, parent: event.ParentToolUseID}
		} else if part.FunctionResponse != nil {
			response := part.FunctionResponse
			isError := false
			content := ""
			if response.Response != nil {
				content, _ = response.Response["content"].(string)
				if failure, ok := response.Response["error"].(string); ok && failure != "" {
					isError = true
					if content != "" {
						content += "\n"
					}
					content += failure
				}
				if success, ok := response.Response["success"].(bool); ok && !success {
					isError = true
				}
				if content == "" {
					encoded, _ := json.Marshal(p.redactor.RedactMap(response.Response))
					content = string(encoded)
				}
			}
			blocks = append(blocks, map[string]any{"type": "tool_result", "tool_use_id": response.ID, "content": p.redactor.Redact(content), "is_error": isError})
		} else if part.Text != "" {
			value := p.redactor.Redact(part.Text)
			text.WriteString(value)
			blocks = append(blocks, map[string]any{"type": "text", "text": value})
		} else if part.InlineData != nil && strings.HasPrefix(part.InlineData.MIMEType, "image/") && len(blocks) > 0 {
			// Images belong to the preceding tool result, not a new user turn.
			if result, ok := blocks[len(blocks)-1].(map[string]any); ok && result["type"] == "tool_result" {
				var contents []any
				if previous, ok := result["content"].([]any); ok {
					contents = previous
				} else {
					contents = []any{map[string]any{"type": "text", "text": result["content"]}}
				}
				result["content"] = append(contents, map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": part.InlineData.MIMEType, "data": base64.StdEncoding.EncodeToString(part.InlineData.Data)}})
				ends[len(ends)-1] = i + 1
			}
		}
		if len(blocks) > previousCount {
			ends = append(ends, i+1)
		}
	}
	if len(blocks) == 0 {
		return
	}
	if event.Content.Role == genai.RoleModel {
		id := uuid.NewString()
		message := map[string]any{"id": event.ID, "type": "message", "role": "assistant", "model": event.Model, "content": blocks, "stop_reason": sdkStopReason(event.Response), "stop_sequence": nil, "usage": sdkUsage(event.Response)}
		frame := map[string]any{"type": "assistant", "uuid": id, "message": message, "parent_tool_use_id": sdkParent(event.ParentToolUseID)}
		if event.Kind == "aborted_content" || errors.Is(event.Err, context.Canceled) {
			frame["aborted"], message["stop_reason"] = true, nil
			if p.bindAbortedUUID != nil && event.Kind == "aborted_content" && event.AgentID == "" && event.ParentToolUseID == "" {
				p.bindAbortedUUID(event.Content, id)
			}
		} else {
			p.bindTranscriptFrame(event, id, 0)
		}
		p.emitConversationFrame(event, frame)
		if event.AgentID == "" && event.ParentToolUseID == "" && text.Len() > 0 {
			p.lastText = text.String()
		}
	} else {
		// The last frame owns any trailing parts that have no visible block.
		ends[len(ends)-1] = len(event.Content.Parts)
		p.emitUserContent(event, blocks, ends)
	}
}

func (p *sdkJSONPresenter) emitConversationFrame(event client.MessageEvent, frame map[string]any) {
	if event.AgentID != "" {
		frame["agent_id"] = event.AgentID
	}
	if p.delegated == nil || event.AgentID == "" ||
		(event.Kind != "content" && event.Kind != "aborted_content") {
		p.emit(frame)
		return
	}
	if p.writeErr != nil {
		return
	}
	p.delegated.record(p.lineage, func() (json.RawMessage, error) {
		p.stampFrame(frame)
		frame["parent_agent_id"] = sdkParent(event.ParentAgentID)
		data, err := json.Marshal(frame)
		delete(frame, "parent_agent_id")
		return data, err
	}, func() {
		p.writeErr = p.encoder.Encode(frame)
	})
}

func (p *sdkJSONPresenter) bindTranscriptFrame(event client.MessageEvent, id string, endPart int) {
	if p.bindMessageUUID != nil && event.Kind == "content" && event.AgentID == "" && event.ParentToolUseID == "" {
		p.bindMessageUUID(event.Content, id, endPart)
	}
}

func (p *sdkJSONPresenter) emitUserContent(event client.MessageEvent, blocks []any, ends []int) {
	emit := func(start, end int, result map[string]any) {
		id := uuid.NewString()
		p.bindTranscriptFrame(event, id, ends[end-1])
		frame := map[string]any{"type": "user", "uuid": id, "message": map[string]any{"role": "user", "content": blocks[start:end]}, "parent_tool_use_id": sdkParent(event.ParentToolUseID)}
		if result != nil {
			frame["tool_use_result"] = p.redactor.RedactMap(result)
		}
		p.emitConversationFrame(event, frame)
	}
	start := 0
	for i, block := range blocks {
		fields, _ := block.(map[string]any)
		id, ok := fields["tool_use_id"].(string)
		if !ok || fields["type"] != "tool_result" {
			continue
		}
		key := event.ParentToolUseID + "\x00" + id
		pending := p.pending[key]
		delete(p.pending, key)
		var result map[string]any
		if fields["is_error"] == true || len(pending.result) == 0 || json.Unmarshal(pending.result, &result) != nil || result == nil {
			continue
		}
		if i > start {
			emit(start, i, nil)
		}
		emit(i, i+1, result)
		start = i + 1
	}
	if start < len(blocks) {
		emit(start, len(blocks), nil)
	}
}

func (p *sdkJSONPresenter) Result() string {
	p.mu.Lock()
	value := p.lastText
	p.mu.Unlock()
	if value != "" {
		return value
	}
	return p.stdoutPresenter.Result()
}
func (p *sdkJSONPresenter) Err() error { p.mu.Lock(); defer p.mu.Unlock(); return p.writeErr }

// SDKResult maps terminal outcomes without claiming unsupported cost tariffs.
// Extra usage fields remain provider-reported; total input is split into the
// disjoint Anthropic cache/uncached counters expected by the SDK.
func SDKResult(result HeadlessResult, apiDuration time.Duration, cacheCreation int) map[string]any {
	subtype := "success"
	if result.Status != "success" {
		subtype = "error_during_execution"
		if result.Error != nil {
			switch result.Error.Kind {
			case "max_turns":
				subtype = "error_max_turns"
			case "budget", "budget_exceeded":
				subtype = "error_max_budget_usd"
			case "structured_output":
				subtype = "error_max_structured_output_retries"
			}
		}
	}
	creation := min(max(0, cacheCreation), max(0, result.Usage.InputTokens-result.Usage.CacheReadInputTokens))
	frame := map[string]any{"type": "result", "subtype": subtype, "duration_ms": result.DurationMS, "duration_api_ms": apiDuration.Milliseconds(), "is_error": result.Status != "success", "num_turns": result.Usage.ModelRounds, "session_id": result.SessionID, "uuid": uuid.NewString(), "result": result.Result, "total_cost_usd": result.Cost.EstimatedUSD, "cost_tracked": result.Cost.Tracked, "permission_denials": append([]tools.PermissionDenial{}, result.PermissionDenials...), "files_changed": append([]string{}, result.FilesChanged...), "usage": map[string]any{"input_tokens": max(0, result.Usage.InputTokens-result.Usage.CacheReadInputTokens-creation), "output_tokens": result.Usage.OutputTokens, "cache_read_input_tokens": result.Usage.CacheReadInputTokens, "cache_creation_input_tokens": creation}}
	if result.FilesChangedPartial {
		frame["files_changed_partial"] = true
	}
	frame["verification"], frame["incomplete"] = result.Verification, result.Incomplete
	frame["sandbox"] = result.Sandbox
	frame["claim_mismatch"] = result.ClaimMismatch
	frame["timing"] = result.Timing
	if result.Error != nil {
		frame["errors"] = []string{result.Error.Message}
		frame["error"] = result.Error
	}
	if result.StructuredOutput != nil {
		frame["structured_output"] = *result.StructuredOutput
	}
	return frame
}

func (p *sdkJSONPresenter) Complete(result HeadlessResult, usage chat.SDKSessionUsage) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.sessionID = result.SessionID
	for _, key := range p.pendingOrder {
		if call, ok := p.pending[key]; ok && call.parent == "" {
			p.emit(map[string]any{"type": "user", "parent_tool_use_id": sdkParent(call.parent), "message": map[string]any{"role": "user", "content": []any{map[string]any{"type": "tool_result", "tool_use_id": call.id, "is_error": true, "content": "Tool result unavailable: turn ended before a result was recorded."}}}})
		}
	}
	frame := SDKResult(result, p.apiDuration, 0)
	if p.taskReport != nil {
		frame["origin"] = map[string]any{"kind": "task-notification", "producer": "session-task", "runId": p.taskReport.runID}
	}
	frame["modelUsage"] = usage.Models
	frame["total_cost_usd"] = usage.CostUSD
	frame["cost_tracked"] = len(usage.Models) > 0 && !usage.Incomplete
	frame["usage"] = p.rootUsage
	frame["gokin"] = result
	frame["stop_reason"] = nil
	frame["result"] = p.redactor.Redact(result.Result)
	p.emit(p.redactor.RedactMap(frame))
	if p.hostState {
		p.emit(map[string]any{"type": "system", "subtype": "session_state_changed", "state": "idle", "sdk_host_only": true})
	}
	return p.writeErr
}
