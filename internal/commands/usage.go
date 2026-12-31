package commands

import (
	"context"
	"fmt"
)

// UsageCommand displays the recorded model usage for the current session.
type UsageCommand struct{}

func (*UsageCommand) Name() string        { return "usage" }
func (*UsageCommand) Description() string { return "Show session token usage and estimated cost" }
func (*UsageCommand) Usage() string       { return "/usage" }
func (*UsageCommand) GetMetadata() CommandMetadata {
	return CommandMetadata{Category: CategorySession}
}

func (c *UsageCommand) Execute(ctx context.Context, args []string, app AppInterface) (string, error) {
	if len(args) != 0 {
		return "", fmt.Errorf("usage: %s", c.Usage())
	}
	source, ok := app.(interface {
		UsageReport(context.Context) (string, error)
	})
	if !ok {
		return "", fmt.Errorf("session usage is unavailable")
	}
	return source.UsageReport(ctx)
}
