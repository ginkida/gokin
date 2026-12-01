package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"

	"github.com/google/uuid"
	"gokin/internal/hooks"
	"gokin/internal/permission"
	"gokin/internal/pluginpolicy"
)

type sdkPermissionReply struct {
	payload json.RawMessage
	err     error
}
type sdkPermissionBroker struct {
	mu         sync.Mutex
	out        io.Writer
	pending    map[string]chan sdkPermissionReply
	closed     error
	interrupts chan chan struct{}
	grants     sdkPermissionGrantHost
}

type sdkPermissionGrantHost interface {
	SDKPermissionGrantDestinations(context.Context) []string
	CommitSDKPermissionGrant(context.Context, string, string, string, func() bool) error
	RevokeSDKSessionDirectories(context.Context, []string, string, func() bool) error
	RevokeSDKPermissionRules(context.Context, string, []string, string, func() bool) error
	SDKCanOfferAcceptEdits(context.Context) bool
	CommitSDKAcceptEdits(context.Context, string, func() bool) error
}

type sdkPermissionRuleValue struct {
	ToolName    string `json:"toolName"`
	RuleContent string `json:"ruleContent"`
}

type sdkPermissionUpdate struct {
	Type        string                   `json:"type"`
	Destination string                   `json:"destination"`
	Behavior    string                   `json:"behavior,omitempty"`
	Mode        string                   `json:"mode,omitempty"`
	Rules       []sdkPermissionRuleValue `json:"rules,omitempty"`
	Directories []string                 `json:"directories,omitempty"`
}

func (b *sdkPermissionBroker) suggestions(ctx context.Context, input permission.PromptInput) []sdkPermissionUpdate {
	suggestions := []sdkPermissionUpdate{}
	if b.grants == nil {
		return suggestions
	}
	if input.ToolName == "notebook_edit" {
		path, _ := input.Args["notebook_path"].(string)
		if _, _, eligible := permission.SDKFileApprovalRule("edit", path, permission.WorkDirFromContext(ctx)); eligible && b.grants.SDKCanOfferAcceptEdits(ctx) {
			suggestions = append(suggestions, sdkPermissionUpdate{Type: "setMode", Destination: "session", Mode: "acceptEdits"})
		}
		return suggestions
	}
	var tool, content string
	if input.ToolName == "bash" {
		content = sdkBashApprovalRule(input)
		tool = "Bash"
	} else {
		path, _ := input.Args["file_path"].(string)
		tool, content, _ = permission.SDKFileApprovalRule(input.ToolName, path, permission.WorkDirFromContext(ctx))
	}
	if content == "" {
		return suggestions
	}
	for _, destination := range b.grants.SDKPermissionGrantDestinations(ctx) {
		suggestions = append(suggestions, sdkPermissionUpdate{
			Type: "addRules", Behavior: "allow", Destination: destination,
			Rules: []sdkPermissionRuleValue{{ToolName: tool, RuleContent: content}},
		})
	}
	if tool == "Edit" && b.grants.SDKCanOfferAcceptEdits(ctx) {
		suggestions = append(suggestions, sdkPermissionUpdate{Type: "setMode", Destination: "session", Mode: "acceptEdits"})
	}
	return suggestions
}

func sdkBashApprovalRule(input permission.PromptInput) string {
	command, _ := input.Args["command"].(string)
	background, _ := input.Args["run_in_background"].(bool)
	if command == "" || strings.TrimSpace(command) != command || background ||
		strings.ContainsAny(command, "*?[]{}()|&;<>$\x60\r\n") {
		return ""
	}
	danger, _ := permission.ClassifyBashArgs(input.Args)
	if danger != permission.BashDangerNone {
		return ""
	}
	if _, err := permission.CanonicalizeTemporaryToolGrants([]string{"Bash(" + command + ")"}); err != nil {
		return ""
	}
	return command
}

func newSDKPermissionBroker(out io.Writer) *sdkPermissionBroker {
	return &sdkPermissionBroker{out: out, pending: map[string]chan sdkPermissionReply{}, interrupts: make(chan chan struct{})}
}
func (b *sdkPermissionBroker) close(err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed != nil {
		return
	}
	b.closed = err
	for id, ch := range b.pending {
		delete(b.pending, id)
		ch <- sdkPermissionReply{err: err}
	}
}
func (b *sdkPermissionBroker) deliver(data json.RawMessage) {
	var frame struct {
		Response struct {
			ID       string          `json:"request_id"`
			Subtype  string          `json:"subtype"`
			Response json.RawMessage `json:"response"`
			Error    string          `json:"error"`
		} `json:"response"`
	}
	if json.Unmarshal(data, &frame) != nil {
		return
	}
	b.mu.Lock()
	ch := b.pending[frame.Response.ID]
	delete(b.pending, frame.Response.ID)
	b.mu.Unlock()
	if ch == nil {
		return
	}
	reply := sdkPermissionReply{payload: frame.Response.Response}
	if frame.Response.Subtype != "success" {
		reply.err = errors.New("SDK callback failed: " + frame.Response.Error)
	}
	ch <- reply
}

// request is shared by permissions and hooks. IDs belong to this connection;
// cancellation removes its waiter before any later reply can be consumed.
func (b *sdkPermissionBroker) request(ctx context.Context, request map[string]any) (json.RawMessage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	id := uuid.NewString()
	ch := make(chan sdkPermissionReply, 1)
	b.mu.Lock()
	if b.closed != nil {
		err := b.closed
		b.mu.Unlock()
		return nil, err
	}
	if len(b.pending) >= 32 {
		b.mu.Unlock()
		return nil, errors.New("too many pending SDK callbacks")
	}
	b.pending[id] = ch
	b.mu.Unlock()
	defer func() { b.mu.Lock(); delete(b.pending, id); b.mu.Unlock() }()
	frame := map[string]any{"type": "control_request", "request_id": id, "request": request}
	data, err := json.Marshal(frame)
	if err != nil || len(data) > maxHeadlessStdinBytes {
		return nil, errors.New("SDK callback request exceeds protocol limits")
	}
	data = append(data, '\n')
	if _, err = b.out.Write(data); err != nil {
		return nil, err
	}
	var reply sdkPermissionReply
	select {
	case reply = <-ch:
	case <-ctx.Done():
		_ = json.NewEncoder(b.out).Encode(map[string]any{"type": "control_cancel_request", "request_id": id})
		return nil, ctx.Err()
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if reply.err != nil {
		return nil, reply.err
	}
	if err := pluginpolicy.ValidateJSON(reply.payload); err != nil {
		return nil, err
	}
	return reply.payload, nil
}

func (b *sdkPermissionBroker) prompt(ctx context.Context, req *permission.Request) (permission.Decision, error) {
	input, ok := permission.PromptInputFromContext(ctx)
	if !ok || input.ToolUseID == "" {
		return permission.DecisionDeny, errors.New("SDK permission request has no tool invocation identity")
	}
	name := hooks.RuntimeInfoFromContext(ctx).ToolNameOverride
	if name == "" {
		name = hooks.ClaudeToolName(input.ToolName)
	}
	var suggestions []sdkPermissionUpdate
	if req.PlanFileReview || req.WorktreeDiscard {
		suggestions = []sdkPermissionUpdate{}
	} else if req.DirectoryApproval != "" {
		suggestions = []sdkPermissionUpdate{{
			Type: "addDirectories", Destination: "session", Directories: []string{req.DirectoryApproval},
		}}
	} else {
		suggestions = b.suggestions(ctx, input)
	}
	request := map[string]any{"subtype": "can_use_tool", "tool_name": name, "tool_use_id": input.ToolUseID, "input": input.Args, "decision_reason": req.Reason, "permission_suggestions": suggestions, "suppress_always_allow_rule": len(suggestions) == 0}
	if req.PlanFileReview {
		request["decision_reason_type"] = "mode"
	}
	if input.MCPServer != nil {
		request["mcp_server"] = input.MCPServer
	}
	payload, err := b.request(ctx, request)
	if err != nil {
		return permission.DecisionDeny, err
	}
	var result struct {
		Behavior           string            `json:"behavior"`
		UpdatedInput       map[string]any    `json:"updatedInput"`
		UpdatedPermissions []json.RawMessage `json:"updatedPermissions"`
		ToolUseID          string            `json:"toolUseID"`
		Message            string            `json:"message"`
		Interrupt          bool              `json:"interrupt"`
	}
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.UseNumber()
	if err := decoder.Decode(&result); err != nil {
		return permission.DecisionDeny, err
	}
	if result.ToolUseID != "" && result.ToolUseID != input.ToolUseID {
		return permission.DecisionDeny, errors.New("SDK permission reply refers to another tool")
	}
	if result.Behavior == "deny" {
		if result.Interrupt {
			ack := make(chan struct{})
			select {
			case b.interrupts <- ack:
			case <-ctx.Done():
				return permission.DecisionDeny, ctx.Err()
			}
			select {
			case <-ack:
			case <-ctx.Done():
			}
		}
		return permission.DecisionDeny, fmt.Errorf("SDK permission denied: %s", result.Message)
	}
	if result.Behavior != "allow" {
		return permission.DecisionDeny, errors.New("invalid SDK permission behavior")
	}
	if result.UpdatedInput != nil {
		expected, _ := json.Marshal(input.Args)
		updated, _ := json.Marshal(result.UpdatedInput)
		if !bytes.Equal(expected, updated) {
			// Tool inputs use the same JSON value representation as model arguments.
			// Keep the original request immutable; the dispatcher revalidates the copy.
			if err := json.Unmarshal(updated, &req.UpdatedInput); err != nil {
				return permission.DecisionDeny, err
			}
		}
	}
	if req.WorktreeDiscard && (req.UpdatedInput != nil || len(result.UpdatedPermissions) != 0) {
		return permission.DecisionDeny, errors.New("worktree discard approval requires the original input and no permission updates")
	}
	if req.PlanFileReview && len(result.UpdatedPermissions) != 0 {
		return permission.DecisionDeny, errors.New("SDK plan approval cannot change session permissions")
	}
	if len(result.UpdatedPermissions) != 0 || req.DirectoryApproval != "" {
		if len(result.UpdatedPermissions) != 1 || req.UpdatedInput != nil {
			return permission.DecisionDeny, errors.New("SDK permission update requires exactly one update and original tool input")
		}
		var update sdkPermissionUpdate
		decoder := json.NewDecoder(bytes.NewReader(result.UpdatedPermissions[0]))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&update); err != nil {
			return permission.DecisionDeny, err
		}
		if update.Type == "removeDirectories" && req.DirectoryApproval == "" {
			if b.grants == nil || update.Destination != "session" || len(update.Directories) == 0 ||
				update.Behavior != "" || update.Mode != "" || len(update.Rules) != 0 {
				return permission.DecisionDeny, errors.New("SDK directory removal requires session paths")
			}
			workDir := permission.WorkDirFromContext(ctx)
			req.RestrictPermissions = func(ctx context.Context, current func() bool) error {
				return b.grants.RevokeSDKSessionDirectories(ctx, update.Directories, workDir, current)
			}
			return permission.DecisionAllow, nil
		}
		if update.Type == "removeRules" && req.DirectoryApproval == "" {
			if b.grants == nil || update.Behavior != "allow" || update.Mode != "" || len(update.Rules) == 0 || len(update.Directories) != 0 {
				return permission.DecisionDeny, errors.New("SDK rule removal requires an allow rule list")
			}
			rules := make([]string, 0, len(update.Rules))
			for _, rule := range update.Rules {
				if rule.ToolName == "" || strings.ContainsAny(rule.ToolName, "() \t\r\n") {
					return permission.DecisionDeny, errors.New("invalid SDK rule tool name")
				}
				raw := rule.ToolName
				if rule.RuleContent != "" {
					raw += "(" + rule.RuleContent + ")"
				}
				rules = append(rules, raw)
			}
			workDir := permission.WorkDirFromContext(ctx)
			req.PermissionUpdateBeforeExecution = true
			req.PermissionUpdate = func(ctx context.Context, _ string, current func() bool) error {
				return b.grants.RevokeSDKPermissionRules(ctx, update.Destination, rules, workDir, current)
			}
			return permission.DecisionAllow, nil
		}
		if !slices.ContainsFunc(suggestions, func(offer sdkPermissionUpdate) bool {
			return offer.Type == update.Type && offer.Behavior == update.Behavior && offer.Mode == update.Mode &&
				offer.Destination == update.Destination && slices.Equal(offer.Rules, update.Rules) &&
				slices.Equal(offer.Directories, update.Directories)
		}) {
			return permission.DecisionDeny, errors.New("SDK permission update did not match an offered update")
		}
		if req.DirectoryApproval != "" {
			req.DirectoryApproved = true
			return permission.DecisionAllow, nil
		}
		workDir := permission.WorkDirFromContext(ctx)
		if update.Type == "setMode" {
			req.PermissionUpdateBeforeExecution = true
			req.PermissionUpdate = func(ctx context.Context, _ string, current func() bool) error {
				return b.grants.CommitSDKAcceptEdits(ctx, workDir, current)
			}
			return permission.DecisionAllow, nil
		}
		rule := update.Rules[0].ToolName + "(" + update.Rules[0].RuleContent + ")"
		req.PermissionUpdate = func(ctx context.Context, executedPath string, current func() bool) error {
			if input.ToolName != "bash" {
				name, pattern, ok := permission.SDKFileApprovalRule(input.ToolName, executedPath, workDir)
				if !ok || (sdkPermissionRuleValue{ToolName: name, RuleContent: pattern}) != update.Rules[0] {
					return errors.New("the accessed file differs from the saved approval")
				}
			}
			return b.grants.CommitSDKPermissionGrant(ctx, update.Destination, rule, workDir, current)
		}
	}
	return permission.DecisionAllow, nil
}
