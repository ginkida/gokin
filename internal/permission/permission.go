package permission

import (
	"context"
	"fmt"
	"strings"
	"sync"
)

// Level represents the permission level for a tool.
type Level string

const (
	// LevelAllow allows the tool to execute without asking.
	LevelAllow Level = "allow"
	// LevelAsk prompts the user before executing.
	LevelAsk Level = "ask"
	// LevelDeny denies execution of the tool.
	LevelDeny Level = "deny"
)

// RiskLevel indicates how risky a tool operation is.
type RiskLevel int

const (
	// RiskLow for read-only operations (read, glob, grep).
	RiskLow RiskLevel = iota
	// RiskMedium for file modifications (write, edit).
	RiskMedium
	// RiskHigh for system operations (bash).
	RiskHigh
)

func (r RiskLevel) String() string {
	switch r {
	case RiskLow:
		return "low"
	case RiskMedium:
		return "medium"
	case RiskHigh:
		return "high"
	default:
		return "unknown"
	}
}

// Request represents a permission request for a tool execution.
type Request struct {
	PlanFileReview                  bool
	WorktreeDiscard                 bool
	DirectoryApproval               string
	DirectoryApproved               bool
	PermissionUpdate                func(context.Context, string, func() bool) error
	PermissionUpdateBeforeExecution bool
	RestrictPermissions             func(context.Context, func() bool) error
	UpdatedInput                    map[string]any
	ToolName                        string         // Name of the tool
	Args                            map[string]any // Arguments passed to the tool
	RiskLevel                       RiskLevel      // Risk level of the operation
	Reason                          string         // Human-readable reason for the request
}

// NewRequest creates a new permission request.
func NewRequest(toolName string, args map[string]any) *Request {
	return &Request{
		ToolName:  toolName,
		Args:      args,
		RiskLevel: GetToolRiskLevel(toolName),
		Reason:    buildReason(toolName, args),
	}
}

// Decision represents the user's decision on a permission request.
type Decision int

const (
	// DecisionPending means the user hasn't decided yet.
	DecisionPending Decision = iota
	// DecisionAllow allows this specific execution.
	DecisionAllow
	// DecisionAllowSession allows this tool for the session.
	DecisionAllowSession
	// DecisionDeny denies this specific execution.
	DecisionDeny
	// DecisionDenySession denies this tool for the session.
	DecisionDenySession
)

// Response represents the result of a permission check.
type Response struct {
	UpdatedInput                    map[string]any
	approvalCurrent                 func(context.Context) bool
	bashCurrent                     func(context.Context) bool
	permissionUpdate                func(context.Context, string, func() bool) error
	PermissionUpdateBeforeExecution bool
	Allowed                         bool
	Decision                        Decision
	Reason                          string
}

type scopedBashApprovalKey struct{}

func (r *Response) WithScopedBashApproval(ctx context.Context) context.Context {
	return context.WithValue(ctx, scopedBashApprovalKey{}, r.bashCurrent)
}

func ScopedBashApprovalCurrent(ctx context.Context) bool {
	current, _ := ctx.Value(scopedBashApprovalKey{}).(func(context.Context) bool)
	return current == nil || current(ctx)
}

func HasScopedBashApproval(ctx context.Context) bool {
	current, _ := ctx.Value(scopedBashApprovalKey{}).(func(context.Context) bool)
	return current != nil
}

func (r *Response) HasPermissionUpdate() bool {
	return r.permissionUpdate != nil
}

func (r *Response) CommitPermissionUpdate(ctx context.Context, executedPath string) error {
	if r.permissionUpdate == nil {
		return nil
	}
	current := func() bool { return r.ApprovalCurrent(ctx) }
	if !current() {
		return fmt.Errorf("permission approval changed before the update")
	}
	update := r.permissionUpdate
	r.permissionUpdate = nil
	return update(ctx, executedPath, current)
}

// Per-tool risk level overrides — used by MCP servers to signal that their
// tools should be treated with a specific level regardless of the default
// heuristic (which knows nothing about 3rd-party MCP tools).
var (
	riskOverridesMu sync.RWMutex
	riskOverrides   = make(map[string]RiskLevel)
	// mcpToolNames is maintained by the same two functions below. See the
	// comment in SetToolRiskOverride for why the two live together.
	mcpToolNames = make(map[string]struct{})
)

// IsMCPToolName reports whether a registered tool came from an MCP server.
func IsMCPToolName(toolName string) bool {
	if toolName == "" {
		return false
	}
	riskOverridesMu.RLock()
	defer riskOverridesMu.RUnlock()
	_, ok := mcpToolNames[toolName]
	return ok
}

// SetToolRiskOverride registers a risk override for a tool name. MCP servers
// call this when registering their tools so per-server trust levels apply.
// Passing an empty toolName is a no-op.
func SetToolRiskOverride(toolName string, level RiskLevel) {
	if toolName == "" {
		return
	}
	riskOverridesMu.Lock()
	defer riskOverridesMu.Unlock()
	riskOverrides[toolName] = level
	// This table IS the MCP registration chokepoint (every caller registers or
	// removes an MCP server's tools), so it doubles as the set that makes
	// Claude-style `mcp__*` rules matchable — Gokin registers MCP tools under
	// its own `<server>_<tool>` names, so nothing else can identify them.
	// If a non-MCP caller ever needs a risk override, split the two sets.
	mcpToolNames[toolName] = struct{}{}
}

// ClearToolRiskOverride removes an override. Called when an MCP server is
// disconnected so the tool no longer appears in the override table.
func ClearToolRiskOverride(toolName string) {
	riskOverridesMu.Lock()
	defer riskOverridesMu.Unlock()
	delete(riskOverrides, toolName)
	delete(mcpToolNames, toolName)
}

// ParseRiskLevel converts a yaml-friendly string ("low"/"medium"/"high") to a
// RiskLevel. Unknown values default to RiskMedium so a typo doesn't silently
// upgrade a tool to high trust.
func ParseRiskLevel(s string) RiskLevel {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "low":
		return RiskLow
	case "high":
		return RiskHigh
	default:
		return RiskMedium
	}
}

// GetToolRiskLevel returns the risk level for a tool. Overrides registered
// via SetToolRiskOverride take precedence over the built-in heuristic.
func GetToolRiskLevel(toolName string) RiskLevel {
	riskOverridesMu.RLock()
	if override, ok := riskOverrides[toolName]; ok {
		riskOverridesMu.RUnlock()
		return override
	}
	riskOverridesMu.RUnlock()
	switch toolName {
	case "read", "glob", "grep", "tree", "diff", "env", "list_dir", "tool_search",
		"git_status", "git_log", "git_diff", "git_blame",
		"review_changes", "go_to_definition", "find_references", "lsp",
		"history_search", "skill",
		"web_search", "web_fetch", "todo", "update_scratchpad",
		"task_output", "task_stop":
		return RiskLow
	case "mcp_admin":
		// Read actions (list/status/help) are safe, but the same tool can
		// also add/remove MCP servers (which spawns subprocesses + persists
		// config). RiskMedium → asks in caution mode by default. The
		// `mcp_admin{action:list}` calls the model makes for diagnostics
		// will pay one prompt the first time per session in caution mode;
		// in safe mode they go through silently.
		return RiskMedium
	case "write", "edit", "notebook_edit", "git_add", "copy", "move", "mkdir",
		"task", "batch":
		return RiskMedium
	case "bash", "delete", "git_commit", "ssh":
		return RiskHigh
	default:
		return RiskMedium
	}
}

// buildReason creates a human-readable reason for the permission request.
func buildReason(toolName string, args map[string]any) string {
	switch toolName {
	case "write":
		if path, ok := args["file_path"].(string); ok {
			return fmt.Sprintf("Write to file: %s", path)
		}
		return "Write to file"

	case "edit":
		if path, ok := args["file_path"].(string); ok {
			return fmt.Sprintf("Edit file: %s", path)
		}
		return "Edit file"

	case "notebook_edit":
		return fmt.Sprintf("Edit notebook: %s", args["notebook_path"])

	case "bash":
		if cmd, ok := args["command"].(string); ok {
			display := cmd
			if runes := []rune(cmd); len(runes) > 150 {
				display = string(runes[:147]) + "..."
			}
			// Surface ACTION-semantics danger (force-push, reset --hard, sudo,
			// curl|sh, recursive delete) in the prompt so the user confirms with
			// the irreversibility in front of them, not a bare command line.
			if danger, reason := ClassifyBashCommand(cmd); danger == BashDangerElevated {
				return fmt.Sprintf("⚠ %s\nExecute command: %s", reason, display)
			}
			return fmt.Sprintf("Execute command: %s", display)
		}
		return "Execute shell command"

	case "read":
		if path, ok := args["file_path"].(string); ok {
			return fmt.Sprintf("Read file: %s", path)
		}
		return "Read file"

	case "glob":
		if pattern, ok := args["pattern"].(string); ok {
			return fmt.Sprintf("Search files matching: %s", pattern)
		}
		return "Search files"

	case "grep":
		if pattern, ok := args["pattern"].(string); ok {
			return fmt.Sprintf("Search content: %s", pattern)
		}
		return "Search file contents"

	case "mcp_admin":
		return buildMCPAdminReason(args)

	default:
		return fmt.Sprintf("Execute tool: %s", toolName)
	}
}

// buildMCPAdminReason surfaces the action (and, for a server-spawning add,
// the transport + endpoint) so the deciding permission prompt is honest about
// what's about to happen — a diagnostic "list"/"status" call must not render
// identically to an "add" that registers and launches a persistent local
// subprocess (stdio) or connects to a remote endpoint (http).
func buildMCPAdminReason(args map[string]any) string {
	action := "list"
	if a, ok := args["action"].(string); ok && a != "" {
		action = a
	}
	switch action {
	case "add":
		server, _ := args["server"].(string)
		transport, _ := args["transport"].(string)
		switch transport {
		case "stdio":
			cmd, _ := args["command"].(string)
			return fmt.Sprintf("Add MCP server %q — spawns local subprocess: %s", server, cmd)
		case "http":
			url, _ := args["url"].(string)
			return fmt.Sprintf("Add MCP server %q — connects to: %s", server, url)
		default:
			return fmt.Sprintf("Add MCP server %q", server)
		}
	case "remove":
		server, _ := args["server"].(string)
		return fmt.Sprintf("Remove MCP server %q", server)
	default:
		return fmt.Sprintf("MCP admin: %s", action)
	}
}

// ApprovalCurrent fences a rewritten invocation to the exact policy revision
// under which its one-shot approval was issued.
func (r *Response) ApprovalCurrent(ctx context.Context) bool {
	return r != nil && r.approvalCurrent != nil && r.approvalCurrent(ctx)
}
