package app

import (
	"context"
	"errors"
	"fmt"

	"gokin/internal/chat"
	"gokin/internal/ssh"
	"gokin/internal/tools"
)

func (a *App) SSHWorkspace() ssh.Workspace {
	return a.session.SSHWorkspace()
}

func (a *App) SetSSHWorkspace(ctx context.Context, alias, dir string) (ssh.Workspace, error) {
	a.sessionLeaseMu.Lock()
	if !a.sessionManager.PersistenceEnabled() {
		a.sessionLeaseMu.Unlock()
		return ssh.Workspace{}, chat.ErrSessionPersistenceDisabled
	}
	sessionID := a.session.GetID()
	epoch := a.recoveryEpoch.Load()
	a.sessionLeaseMu.Unlock()

	workspace := ssh.Workspace{}
	if alias != "" {
		if a.registry == nil {
			return workspace, errors.New("SSH tool is unavailable")
		}
		registered, _ := a.registry.Get("ssh")
		tool, ok := registered.(*tools.SSHTool)
		if !ok {
			return workspace, errors.New("SSH tool is unavailable")
		}
		resolved, err := tool.ResolveWorkspace(ctx, alias, dir)
		if err != nil {
			return workspace, err
		}
		workspace = resolved
	}

	a.sessionLeaseMu.Lock()
	defer a.sessionLeaseMu.Unlock()
	if err := ctx.Err(); err != nil {
		return ssh.Workspace{}, err
	}
	if a.session.GetID() != sessionID || a.recoveryEpoch.Load() != epoch {
		return ssh.Workspace{}, errors.New("session changed while selecting the SSH workspace; retry in the current session")
	}
	if err := a.sessionManager.ApplyAndSave(func() (func(), error) {
		previous := a.session.SSHWorkspace()
		a.session.SetSSHWorkspace(workspace)
		return func() { a.session.SetSSHWorkspace(previous) }, nil
	}); err != nil {
		return ssh.Workspace{}, fmt.Errorf("save SSH workspace: %w", err)
	}
	return workspace, nil
}
