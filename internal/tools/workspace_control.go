package tools

import (
	"context"
	"fmt"
	"strings"

	"google.golang.org/genai"
)

const EnterWorktreeName = "enter_worktree"
const ExitWorktreeName = "exit_worktree"

func isWorkspaceControl(name string) bool {
	return name == EnterWorktreeName || name == ExitWorktreeName
}

type WorkspaceControlTool struct {
	name string
	run  func(context.Context, map[string]any) (ToolResult, error)
}

func NewWorkspaceControlTool(name string, run func(context.Context, map[string]any) (ToolResult, error)) *WorkspaceControlTool {
	return &WorkspaceControlTool{name: name, run: run}
}

func (t *WorkspaceControlTool) Name() string { return t.name }

func (t *WorkspaceControlTool) Description() string {
	if t.name == EnterWorktreeName {
		return "Open a managed Git worktree as the workspace for this process. Supply a name to create or reuse a worktree, or the path to an existing managed worktree. Call this tool alone."
	}
	return "Return to the original checkout. Keep the worktree or remove a checkout created by this session. Discarding changes requires one-time confirmation. Call this tool alone."
}

func (t *WorkspaceControlTool) Declaration() *genai.FunctionDeclaration {
	properties := map[string]*genai.Schema{
		"name": {Type: genai.TypeString},
		"path": {Type: genai.TypeString},
	}
	var required []string
	if t.name == ExitWorktreeName {
		properties = map[string]*genai.Schema{
			"action":          {Type: genai.TypeString, Enum: []string{"keep", "remove"}},
			"discard_changes": {Type: genai.TypeBoolean, Description: "Request one-time confirmation for deleting local changes and commits with action remove."},
		}
		required = []string{"action"}
	}
	return &genai.FunctionDeclaration{
		Name: t.name, Description: t.Description(),
		Parameters: &genai.Schema{Type: genai.TypeObject, Properties: properties, Required: required},
	}
}

func (t *WorkspaceControlTool) Validate(args map[string]any) error {
	if t.name == ExitWorktreeName {
		action, _ := args["action"].(string)
		if action != "keep" && action != "remove" {
			return fmt.Errorf("action must be keep or remove")
		}
		for key, value := range args {
			switch key {
			case "action":
			case "discard_changes":
				discard, ok := value.(bool)
				if !ok {
					return fmt.Errorf("discard_changes must be a boolean")
				}
				if discard && action != "remove" {
					return fmt.Errorf("discard_changes requires action remove")
				}
			default:
				return fmt.Errorf("unknown ExitWorktree option %q", key)
			}
		}
		return nil
	}
	for key, value := range args {
		text, ok := value.(string)
		if (key != "path" && key != "name") || !ok || strings.TrimSpace(text) == "" || strings.ContainsAny(text, "\r\n\x00") {
			return fmt.Errorf("invalid worktree %s", key)
		}
	}
	if len(args) > 1 {
		return fmt.Errorf("specify either name or path")
	}
	return nil
}

func (t *WorkspaceControlTool) Execute(ctx context.Context, args map[string]any) (ToolResult, error) {
	transition, _ := ctx.Value(executorWorkspaceTransitionKey{}).(*executorWorkspaceTransition)
	if transition == nil || transition.control != t {
		return NewErrorResult("workspace controls require the foreground executor"), nil
	}
	if err := t.Validate(args); err != nil {
		return NewErrorResult(err.Error()), nil
	}
	return t.run(ctx, args)
}
