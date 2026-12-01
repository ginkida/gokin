package commands

import (
	"context"
	"fmt"
	"net"
	"strconv"

	"gokin/internal/ssh"
)

type SSHWorkspaceCommand struct{}

func (c *SSHWorkspaceCommand) Name() string { return "ssh-workspace" }
func (c *SSHWorkspaceCommand) Description() string {
	return "Show, set or clear the session's SSH workspace"
}
func (c *SSHWorkspaceCommand) Usage() string {
	return "/ssh-workspace [<host> <absolute-directory> | clear]"
}
func (c *SSHWorkspaceCommand) GetMetadata() CommandMetadata {
	return CommandMetadata{Category: CategorySession}
}

func (c *SSHWorkspaceCommand) Execute(ctx context.Context, args []string, app AppInterface) (string, error) {
	session, ok := app.(interface {
		SSHWorkspace() ssh.Workspace
		SetSSHWorkspace(context.Context, string, string) (ssh.Workspace, error)
	})
	if !ok {
		return "", fmt.Errorf("SSH workspace selection is unavailable")
	}
	switch {
	case len(args) == 0:
		workspace := session.SSHWorkspace()
		if workspace.Alias == "" {
			return "No SSH workspace selected.", nil
		}
		return describeSSHWorkspace(workspace), nil
	case len(args) == 1 && args[0] == "clear":
		if _, err := session.SetSSHWorkspace(ctx, "", ""); err != nil {
			return "", err
		}
		return "SSH workspace cleared.", nil
	case len(args) == 2 && args[0] != "":
		workspace, err := session.SetSSHWorkspace(ctx, args[0], args[1])
		if err != nil {
			return "", err
		}
		return describeSSHWorkspace(workspace), nil
	default:
		return "", fmt.Errorf("usage: %s", c.Usage())
	}
}

func describeSSHWorkspace(workspace ssh.Workspace) string {
	endpoint := net.JoinHostPort(workspace.Host, strconv.Itoa(workspace.Port))
	return fmt.Sprintf("SSH workspace %s (%s@%s) in %q", workspace.Alias, workspace.User, endpoint, workspace.Dir)
}
