package hooks

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sync"
	"time"

	"gokin/internal/pluginpolicy"
)

// SDKHookTransport is the host connection's correlated, cancellation-aware RPC.
type SDKHookTransport func(context.Context, map[string]any) (json.RawMessage, error)

type sdkHooksKey struct{}

// SDKHooks owns callbacks for one connection. It is never persisted or copied
// into project settings. Reinitialization cancels every old callback generation.
type SDKHooks struct {
	mu        sync.Mutex
	ctx       context.Context
	transport SDKHookTransport
	scope     *Scope
	cancel    context.CancelFunc
}

type sdkHook struct {
	ctx        context.Context
	callbackID string
	transport  SDKHookTransport
}

func ContextWithSDKHooks(ctx context.Context, transport SDKHookTransport) context.Context {
	return context.WithValue(ctx, sdkHooksKey{}, &SDKHooks{ctx: ctx, transport: transport})
}

// Only lifecycle paths that carry the host context are accepted. SessionStart,
// SessionEnd and background filesystem observers have different owners.
var sdkHookEvents = map[string]bool{
	"PreToolUse": true, "PostToolUse": true, "PostToolUseFailure": true,
	"UserPromptSubmit": true, "Stop": true, "SubagentStop": true, "WorktreeCreate": true,
}

func RegisterSDKHooks(ctx context.Context, manager *Manager, data json.RawMessage) error {
	var definitions map[string][]struct {
		Matcher     string   `json:"matcher"`
		CallbackIDs []string `json:"hookCallbackIds"`
		Timeout     *float64 `json:"timeout"`
		OnFailure   string   `json:"onFailure"`
	}
	if len(data) > 0 {
		if err := pluginpolicy.ValidateJSON(data); err != nil {
			return err
		}
		decoder := json.NewDecoder(bytes.NewReader(data))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&definitions); err != nil {
			return fmt.Errorf("invalid SDK hooks: %w", err)
		}
	}
	binding, _ := ctx.Value(sdkHooksKey{}).(*SDKHooks)
	if len(definitions) > 0 && (binding == nil || binding.transport == nil) {
		return fmt.Errorf("SDK hooks require an active callback transport")
	}
	if len(definitions) > 0 {
		if manager == nil {
			return fmt.Errorf("SDK hooks require a hook manager")
		}
		if err := manager.SkillHookPolicyError(); err != nil {
			return fmt.Errorf("SDK hooks: %w", err)
		}
	}
	if binding == nil {
		return nil
	}
	owner, cancel := context.WithCancel(binding.ctx)
	prepared := &Scope{}
	committed := false
	defer func() {
		if !committed {
			cancel()
		}
	}()
	count := 0
	// Sort events so multiple registrations retain deterministic result order.
	events := make([]string, 0, len(definitions))
	for event := range definitions {
		events = append(events, event)
	}
	slices.Sort(events)
	for _, event := range events {
		if !sdkHookEvents[event] {
			return fmt.Errorf("SDK hook event %q is not supported yet", event)
		}
		for _, matcher := range definitions[event] {
			if matcher.OnFailure != "" && matcher.OnFailure != "continue" && matcher.OnFailure != "block" {
				return fmt.Errorf("invalid SDK hook onFailure")
			}
			timeout := 600 * time.Second
			if matcher.Timeout != nil {
				if *matcher.Timeout <= 0 || *matcher.Timeout > 3600 {
					return fmt.Errorf("SDK hook timeout must be in (0, 3600] seconds")
				}
				timeout = time.Duration(*matcher.Timeout * float64(time.Second))
			}
			if len(matcher.Matcher) > 4096 {
				return fmt.Errorf("SDK hook matcher exceeds 4096 bytes")
			}
			for _, id := range matcher.CallbackIDs {
				count++
				if count > 256 || id == "" || len(id) > 256 {
					return fmt.Errorf("SDK hooks require at most 256 callbacks with bounded nonempty IDs")
				}
				pattern := matcher.Matcher
				if event == "WorktreeCreate" {
					pattern = ""
				}
				definition := ClaudeCommand{Event: event, Matcher: pattern, Timeout: timeout, OnFailure: matcher.OnFailure}
				registration, err := prepared.prepare(fmt.Sprintf("sdk:%d", count), "sdk", false, []ClaudeCommand{definition})
				if err != nil {
					return err
				}
				registration.entries[0].hook.sdk = &sdkHook{ctx: owner, callbackID: id, transport: binding.transport}
				registration.Commit()
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	binding.mu.Lock()
	defer binding.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := binding.ctx.Err(); err != nil {
		return err
	}
	if binding.cancel != nil {
		binding.cancel()
	}
	binding.scope, binding.cancel = prepared, cancel
	committed = true
	return nil
}

func runSDKHooks(ctx context.Context, manager *Manager, kind Type, hctx *Context, handler Handler) []Result {
	binding, _ := ctx.Value(sdkHooksKey{}).(*SDKHooks)
	if binding == nil {
		return nil
	}
	binding.mu.Lock()
	scope := binding.scope
	binding.mu.Unlock()
	if scope == nil || len(scope.snapshotEntries()) == 0 {
		return nil
	}
	if err := manager.SkillHookPolicyError(); err != nil {
		return skillScopeFailure(kind, fmt.Errorf("SDK hooks: %w", err))
	}
	return scope.run(ctx, manager, kind, hctx, handler)
}

func (m *Manager) executeSDKHook(ctx context.Context, hook *Hook, hctx *Context, timeout time.Duration) Result {
	start := time.Now()
	result := Result{Hook: hook}
	finish := func(err error) Result { return Result{Hook: hook, Error: err, Elapsed: time.Since(start)} }
	if err := hook.sdk.ctx.Err(); err != nil {
		return finish(err)
	}
	if !m.HookEnabled(hook) {
		return finish(fmt.Errorf("SDK hook is no longer enabled"))
	}
	revision := m.ExecutionRevision()
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	stop := context.AfterFunc(hook.sdk.ctx, cancel)
	defer stop()
	input, info, err := claudeInput(callCtx, hook, hctx)
	if err != nil {
		return finish(err)
	}
	request := map[string]any{"subtype": "hook_callback", "callback_id": hook.sdk.callbackID, "input": json.RawMessage(input)}
	if info.ToolUseID != "" {
		request["tool_use_id"] = info.ToolUseID
	}
	output, err := hook.sdk.transport(callCtx, request)
	if err != nil {
		return finish(err)
	}
	if err := callCtx.Err(); err != nil {
		return finish(err)
	}
	if err := hook.sdk.ctx.Err(); err != nil {
		return finish(err)
	}
	if err := m.CheckExecutionRevision(revision); err != nil {
		return finish(err)
	}
	if !m.HookEnabled(hook) {
		return finish(fmt.Errorf("SDK hook policy changed while awaiting callback"))
	}
	if len(output) > maxHookOutputBytes {
		return finish(fmt.Errorf("SDK hook response exceeds 64 KiB"))
	}
	if err := pluginpolicy.ValidateJSON(output); err != nil {
		return finish(err)
	}
	if hook.Type == WorktreeCreate {
		path, err := worktreePathFromHookOutput(output)
		if err != nil {
			return finish(err)
		}
		result.WorktreePath = path
		result.Elapsed = time.Since(start)
		return result
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(output, &fields); err != nil || fields == nil {
		return finish(fmt.Errorf("SDK hook response must be an object"))
	}
	for field := range fields {
		switch field {
		case "continue", "suppressOutput", "stopReason", "decision", "reason", "hookSpecificOutput":
		case "systemMessage":
			if hook.Type != UserPromptSubmit {
				return finish(fmt.Errorf("SDK systemMessage is not supported for this event yet"))
			}
		default:
			return finish(fmt.Errorf("SDK hook output field %q is not supported yet", field))
		}
	}
	if raw, present := fields["hookSpecificOutput"]; present && string(raw) != "null" {
		var specific map[string]json.RawMessage
		if err := json.Unmarshal(raw, &specific); err != nil || specific == nil {
			return finish(fmt.Errorf("SDK hookSpecificOutput must be an object"))
		}
		for field := range specific {
			allowed := field == "hookEventName" || field == "additionalContext"
			if hook.Type == PreTool {
				allowed = allowed || field == "permissionDecision" || field == "permissionDecisionReason" || field == "updatedInput"
			}
			if hook.Type == PostTool && hctx.toolResponse != nil {
				allowed = allowed || field == "updatedMCPToolOutput"
			}
			if hook.Type == UserPromptSubmit {
				allowed = allowed || field == "sessionTitle" || field == "suppressOriginalPrompt"
			}
			if !allowed {
				return finish(fmt.Errorf("SDK hookSpecificOutput.%s is not supported for this event yet", field))
			}
		}
	}
	var decision string
	if raw, present := fields["decision"]; present {
		if json.Unmarshal(raw, &decision) != nil || (decision != "approve" && decision != "block") {
			return finish(fmt.Errorf("invalid SDK hook decision"))
		}
	}
	result = interpretClaudeResult(result, string(output), "", 0)
	if result.Error != nil {
		return finish(result.Error)
	}
	result.Elapsed = time.Since(start)
	return result
}

// CheckSDKHookResultsCurrent fences grants and rewritten input immediately
// before dispatch, including a reinitialization after the callback completed.
func CheckSDKHookResultsCurrent(results []Result) error {
	for _, result := range results {
		if result.Hook != nil && result.Hook.sdk != nil && result.Hook.sdk.ctx.Err() != nil {
			return fmt.Errorf("SDK hook registration was revoked before execution")
		}
	}
	return nil
}
