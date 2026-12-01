package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"

	"gokin/internal/permission"
)

// PermissionPromptInput binds UI data to the actual registered implementation,
// never to a model-supplied MCP-looking name or its parent's invocation ID.
func PermissionPromptInput(tool Tool, id string, args map[string]any) permission.PromptInput {
	input := permission.PromptInput{ToolUseID: id, ToolName: tool.Name(), Args: ClonePermissionArgs(args)}
	if source, ok := tool.(interface {
		PermissionMCPServer() *permission.MCPServerInfo
	}); ok {
		if metadata := source.PermissionMCPServer(); metadata != nil {
			owned := *metadata
			input.MCPServer = &owned
		}
	}
	return input
}

// ContextWithSDKApprovedInput authorizes the new arguments during revalidation
// of the same invocation. Other approval requests go to the original handler.
func ContextWithSDKApprovedInput(ctx context.Context, id, name string, approval *permission.Response, scope any) context.Context {
	originalPrompt := permission.PromptHandlerFromContext(ctx)
	approvedArgs, _ := json.Marshal(approval.UpdatedInput)
	permissionArgs := ClonePermissionArgs(approval.UpdatedInput)
	if scope != nil {
		permissionArgs[permission.ExecutionScopeArg] = scope
	}
	expectedPermissionArgs, _ := json.Marshal(permissionArgs)
	return permission.ContextWithPromptHandler(ctx, func(promptCtx context.Context, request *permission.Request) (permission.Decision, error) {
		invocation, ok := permission.PromptInputFromContext(promptCtx)
		if ok && invocation.ToolUseID == id && invocation.ToolName == name {
			input, _ := json.Marshal(invocation.Args)
			actual, _ := json.Marshal(request.Args)
			if request.ToolName != name || string(actual) != string(expectedPermissionArgs) ||
				string(input) != string(approvedArgs) || !approval.ApprovalCurrent(promptCtx) ||
				!reflect.DeepEqual(scope, request.Args[permission.ExecutionScopeArg]) {
				return permission.DecisionDeny, fmt.Errorf("updated input approval no longer matches invocation authority")
			}
			return permission.DecisionAllow, nil
		}
		if originalPrompt != nil {
			return originalPrompt(promptCtx, request)
		}
		return permission.DecisionDeny, fmt.Errorf("updated input approval cannot authorize another invocation")
	})
}
