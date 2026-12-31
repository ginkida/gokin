package commands

import (
	"context"
	"fmt"
)

// ContextUsageCommand displays the current session's context footprint.
type ContextUsageCommand struct{}

func (*ContextUsageCommand) Name() string        { return "context" }
func (*ContextUsageCommand) Description() string { return "Show estimated context usage" }
func (*ContextUsageCommand) Usage() string       { return "/context" }
func (*ContextUsageCommand) GetMetadata() CommandMetadata {
	return CommandMetadata{Category: CategorySession}
}

func (c *ContextUsageCommand) Execute(ctx context.Context, args []string, app AppInterface) (string, error) {
	if len(args) != 0 {
		return "", fmt.Errorf("usage: %s", c.Usage())
	}
	source, ok := app.(interface {
		ContextUsageReport(context.Context) (string, error)
	})
	if !ok {
		return "", fmt.Errorf("context usage is unavailable")
	}
	return source.ContextUsageReport(ctx)
}
