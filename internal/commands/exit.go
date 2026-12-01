package commands

import (
	"context"
	"fmt"
)

type ExitCommand struct{}

func (c *ExitCommand) Name() string        { return "exit" }
func (c *ExitCommand) Description() string { return "Exit the interactive session" }
func (c *ExitCommand) Usage() string       { return "/exit" }
func (c *ExitCommand) GetMetadata() CommandMetadata {
	return CommandMetadata{Category: CategorySession}
}

func (c *ExitCommand) Execute(ctx context.Context, args []string, app AppInterface) (string, error) {
	if len(args) != 0 {
		return "", fmt.Errorf("usage: %s", c.Usage())
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	session, ok := app.(interface{ RequestInteractiveExit() error })
	if !ok {
		return "", fmt.Errorf("/exit requires a running interactive session")
	}
	return "", session.RequestInteractiveExit()
}
