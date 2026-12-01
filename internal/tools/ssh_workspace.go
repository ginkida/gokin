package tools

import (
	"context"
	"fmt"

	"gokin/internal/ssh"
)

// SetWorkspaceSource attaches the current foreground session during tool setup.
func (t *SSHTool) SetWorkspaceSource(source func() ssh.Workspace) {
	t.workspaceSource = source
}

func (t *SSHTool) workspace() ssh.Workspace {
	if t.workspaceSource == nil {
		return ssh.Workspace{}
	}
	return t.workspaceSource()
}

// ResolveWorkspace resolves an alias using the same host and user policy as
// an SSH call. It does not start a connection to the destination.
func (t *SSHTool) ResolveWorkspace(ctx context.Context, alias, dir string) (ssh.Workspace, error) {
	if !ssh.ValidWorkDir(dir) {
		return ssh.Workspace{}, NewValidationError("remote_workdir", "must be an absolute POSIX path without line breaks")
	}
	if err := t.validateAlias(alias); err != nil {
		return ssh.Workspace{}, err
	}
	config, err := t.resolveDestination(ctx, map[string]any{"host": alias})
	if err != nil {
		return ssh.Workspace{}, err
	}
	host, user, port := config.Destination()
	return ssh.Workspace{Alias: alias, Host: host, User: user, Port: port, Dir: dir}, nil
}

func (t *SSHTool) validateAlias(host string) error {
	if !ssh.ValidHost(host) {
		return NewValidationError("host", "contains disallowed characters")
	}
	if result := t.validator.ValidateHost(host); !result.Valid {
		return NewValidationError("host", result.Reason)
	}
	return nil
}

func validateSSHWorkspaceArgs(args map[string]any, action string) error {
	if _, supplied := args["workspace_id"]; !supplied {
		return nil
	}
	id, ok := GetString(args, "workspace_id")
	if !ok || id == "" {
		return NewValidationError("workspace_id", "must be the ID returned by action=workspace")
	}
	switch action {
	case "execute", "upload", "download":
	default:
		return NewValidationError("workspace_id", "applies to commands and file transfers")
	}
	if _, supplied := args["remote_workdir"]; !supplied {
		return NewValidationError("remote_workdir", "required with workspace_id")
	}
	for _, key := range []string{"user", "port", "key_path"} {
		if _, overridden := args[key]; overridden {
			return NewValidationError(key, "cannot override a saved workspace's SSH connection settings")
		}
	}
	return nil
}

func (t *SSHTool) showWorkspace() ToolResult {
	workspace := t.workspace()
	if workspace.Alias == "" {
		return NewSuccessResult("No SSH workspace selected. The user can select one with /ssh-workspace <host> <absolute-directory>.")
	}
	return NewSuccessResultWithData(
		fmt.Sprintf("Saved SSH workspace\nhost: %s\nremote_workdir: %q\nworkspace_id: %s", workspace.Alias, workspace.Dir, workspace.ID()),
		map[string]any{"host": workspace.Alias, "remote_workdir": workspace.Dir, "workspace_id": workspace.ID()},
	)
}
