package permission

import (
	"context"
	"encoding/json"
	"fmt"
)

// ToolRequirement is supplied by the registered implementation, not by model
// input. It can only narrow ordinary permission policy. BindApproval records
// the validated dispatcher's decision for a backend that checks it again.
type ToolRequirement struct {
	Decision     string
	Current      func() bool
	BindApproval func(context.Context) context.Context
}
type toolRequirementKey struct{}
type boundToolRequirement struct {
	tool, input string
	requirement *ToolRequirement
}

func ContextWithToolRequirement(ctx context.Context, tool string, args map[string]any, requirement *ToolRequirement) context.Context {
	input, err := json.Marshal(args)
	if err != nil {
		return ctx
	}
	return context.WithValue(ctx, toolRequirementKey{}, boundToolRequirement{tool, string(input), requirement})
}

func toolRequirementFor(ctx context.Context, tool string, args map[string]any) *ToolRequirement {
	bound, ok := ctx.Value(toolRequirementKey{}).(boundToolRequirement)
	if !ok || bound.tool != tool {
		return nil
	}
	input, err := json.Marshal(args)
	if err != nil || string(input) != bound.input {
		if bound.requirement != nil {
			return &ToolRequirement{Decision: "deny"}
		}
		return nil
	}
	return bound.requirement
}

func (r *ToolRequirement) Valid() bool { return r == nil || r.Current == nil || r.Current() }

func BindToolRequirementApproval(ctx context.Context, tool string, args map[string]any) (context.Context, error) {
	if err := ctx.Err(); err != nil {
		return ctx, err
	}
	r := toolRequirementFor(ctx, tool, args)
	if !r.Valid() {
		return ctx, fmt.Errorf("tool policy changed before execution")
	}
	if r != nil {
		if r.Decision == "deny" {
			return ctx, fmt.Errorf("tool is denied by its server policy")
		}
		if r.BindApproval != nil {
			ctx = r.BindApproval(ctx)
		}
	}
	return ctx, nil
}
