package tools

import (
	"context"
	"gokin/internal/permission"
)

func ContextWithToolRequirement(ctx context.Context, tool Tool, args map[string]any) (context.Context, bool) {
	var requirement *permission.ToolRequirement
	if source, ok := tool.(interface {
		PermissionRequirement(map[string]any) *permission.ToolRequirement
	}); ok {
		requirement = source.PermissionRequirement(args)
	}
	ctx = permission.ContextWithToolRequirement(ctx, tool.Name(), args, requirement)
	return ctx, requirement != nil && requirement.Decision != ""
}
