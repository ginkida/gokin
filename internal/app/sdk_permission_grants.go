package app

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"gokin/internal/claudesources"
	"gokin/internal/fileutil"
	"gokin/internal/hooks"
	"gokin/internal/mcp"
	"gokin/internal/permission"
	"gokin/internal/plugins"
)

// SDKPermissionGrantDestinations is used only on the local process transport.
func (a *App) SDKPermissionGrantDestinations(ctx context.Context) []string {
	if !mcp.IsLocalSDKMCPControl(ctx) {
		return nil
	}
	a.mu.Lock()
	config, manager, hooks := a.config, a.permManager, a.hooksManager
	closed := a.shuttingDown
	a.mu.Unlock()
	if closed || config == nil || manager == nil || manager.FileToolPolicySnapshot().ManagedOnly {
		return nil
	}
	destinations := []string{"session"}
	if !config.Bare && hooks != nil && hooks.ClaudeWorkspaceTrusted() &&
		hooks.ClaudeSettingSources().Includes(claudesources.Local) {
		destinations = append(destinations, "localSettings")
	}
	return destinations
}

func (a *App) CommitSDKPermissionGrant(ctx context.Context, destination, rawRule, approvedWorkDir string, current func() bool) error {
	a.sdkSettingsUpdateMu.Lock()
	defer a.sdkSettingsUpdateMu.Unlock()
	if !current() || !slices.Contains(a.SDKPermissionGrantDestinations(ctx), destination) {
		return fmt.Errorf("permission grant destination is unavailable")
	}
	a.mu.Lock()
	manager, hooks, workDir := a.permManager, a.hooksManager, a.workDir
	a.mu.Unlock()
	if workDir != approvedWorkDir {
		return fmt.Errorf("permission grant workspace changed")
	}
	stillCurrent := func() bool {
		a.mu.Lock()
		same := !a.shuttingDown && a.workDir == workDir && a.permManager == manager && a.hooksManager == hooks
		a.mu.Unlock()
		return same && current() && slices.Contains(a.SDKPermissionGrantDestinations(ctx), destination)
	}
	rule, err := permission.NewFileToolRule(permission.LevelAllow, destination, rawRule, workDir, "")
	if err != nil {
		return err
	}
	if destination == "localSettings" {
		writer, err := sdkPermissionSettingsWriter(hooks, workDir)
		if err != nil {
			return err
		}
		err = writer.AppendSDKLocalPermission(ctx, rawRule, stillCurrent)
		if err != nil && !errors.Is(err, fileutil.ErrAtomicWriteCommitUncertain) {
			return err
		}
		if !stillCurrent() {
			return errors.Join(err, fmt.Errorf("permission authority changed before the saved rule was activated"))
		}
		return errors.Join(err, manager.AddApprovedFileToolRule(rule))
	}
	if !stillCurrent() {
		return fmt.Errorf("permission approval changed before the session rule was added")
	}
	return manager.AddApprovedFileToolRule(rule)
}

func (a *App) RevokeSDKPermissionRules(ctx context.Context, destination string, rules []string, workDir string, current func() bool) error {
	a.sdkSettingsUpdateMu.Lock()
	defer a.sdkSettingsUpdateMu.Unlock()
	a.mu.Lock()
	manager, hookManager := a.permManager, a.hooksManager
	a.mu.Unlock()
	stillCurrent := func() bool {
		a.mu.Lock()
		same := !a.shuttingDown && a.workDir == workDir && a.permManager == manager && a.hooksManager == hookManager
		a.mu.Unlock()
		return same && ctx.Err() == nil && current() && slices.Contains(a.SDKPermissionGrantDestinations(ctx), destination)
	}
	for _, rule := range rules {
		if _, err := permission.NewFileToolRule(permission.LevelAllow, destination, rule, workDir, ""); err != nil {
			return err
		}
	}
	if !stillCurrent() {
		return fmt.Errorf("permission removal approval or destination is unavailable")
	}
	var writeErr error
	if destination == "localSettings" {
		writer, err := sdkPermissionSettingsWriter(hookManager, workDir)
		if err != nil {
			return err
		}
		writeErr = writer.RemoveSDKLocalPermissions(ctx, rules, stillCurrent)
		if writeErr != nil && !errors.Is(writeErr, fileutil.ErrAtomicWriteCommitUncertain) {
			return writeErr
		}
	}
	if !stillCurrent() {
		if destination == "localSettings" {
			manager.RemoveFileToolAllows(destination, rules)
		}
		return errors.Join(writeErr, fmt.Errorf("permission authority changed before rule removal completed"))
	}
	manager.RemoveFileToolAllows(destination, rules)
	return writeErr
}

func sdkPermissionSettingsWriter(hookManager *hooks.Manager, workDir string) (*plugins.Manager, error) {
	userDir, managedDir := hookManager.ClaudeSettingsDirectories()
	if userDir == "" {
		return nil, fmt.Errorf("the user settings directory is unavailable")
	}
	return plugins.NewManager(plugins.Options{
		UserDir: userDir, WorkDir: workDir, ManagedDir: managedDir, SettingSources: hookManager.ClaudeSettingSources(),
	})
}
