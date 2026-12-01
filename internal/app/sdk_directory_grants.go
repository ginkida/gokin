package app

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"gokin/internal/mcp"
	"gokin/internal/permission"
	"gokin/internal/security"
)

func (a *App) RevokeSDKSessionDirectories(ctx context.Context, dirs []string, workDir string, current func() bool) error {
	if !mcp.IsLocalSDKMCPControl(ctx) {
		return fmt.Errorf("session directory removal requires a local SDK connection")
	}
	for _, dir := range dirs {
		if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir {
			return fmt.Errorf("session directory removal requires absolute, normalized paths")
		}
	}
	a.directoryGrantMu.Lock()
	defer a.directoryGrantMu.Unlock()
	a.mu.Lock()
	active := a.config != nil && workDir == a.workDir && !a.shuttingDown
	a.mu.Unlock()
	if ctx.Err() != nil || !active || !current() {
		return fmt.Errorf("session directory removal approval is stale")
	}
	a.removeSessionGrantedDirsLocked(dirs)
	return nil
}

func (a *App) promptSDKDirectoryGrant(ctx context.Context, toolName, path, dir string) (bool, error) {
	input, ok := permission.PromptInputFromContext(ctx)
	target, _ := input.Args["file_path"].(string)
	if !ok || input.ToolName != toolName || target != path ||
		(toolName != "read" && toolName != "edit" && toolName != "write") {
		return false, fmt.Errorf("directory approval requires one file from the current SDK invocation")
	}
	a.mu.Lock()
	manager, workDir := a.permManager, a.workDir
	cfg := a.config
	a.mu.Unlock()
	if cfg == nil || manager == nil || manager.IsDontAsk() || !slices.Contains(a.SDKPermissionGrantDestinations(ctx), "session") {
		return false, fmt.Errorf("directory approval is unavailable under the current permission policy")
	}
	secretPaths := slices.Clone(cfg.Tools.AllowSecretPaths)
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() || !sameSDKDirectory(dir, info) {
		return false, fmt.Errorf("the directory is unavailable")
	}
	inScope, err := security.IsPathWithinAny(path, []string{dir}, secretPaths)
	if err != nil || !inScope {
		return false, fmt.Errorf("the requested file is outside the grantable directory")
	}
	current := manager.SDKModeFence()
	req := permission.NewRequest(toolName, input.Args)
	req.DirectoryApproval = dir
	req.Reason = fmt.Sprintf("Grant access to %s for the current session", dir)
	reply, err := permission.PromptHandlerFromContext(ctx)(ctx, req)
	if err != nil || reply != permission.DecisionAllow || !req.DirectoryApproved {
		return false, err
	}
	a.ensureSDKRootBaseline()
	a.directoryGrantMu.Lock()
	defer a.directoryGrantMu.Unlock()
	a.mu.Lock()
	same := a.permManager == manager && a.workDir == workDir && a.config == cfg && !a.shuttingDown
	a.mu.Unlock()
	if ctx.Err() != nil || !same || !current() || manager.IsDontAsk() ||
		!sameSDKDirectory(dir, info) || !slices.Contains(a.SDKPermissionGrantDestinations(ctx), "session") {
		return false, fmt.Errorf("directory approval changed before it was applied")
	}
	inScope, err = security.IsPathWithinAny(path, []string{dir}, secretPaths)
	if err != nil || !inScope {
		return false, fmt.Errorf("the requested file moved outside the approved directory")
	}
	if _, err := a.grantResolvedDirLocked(dir, false, info); err != nil {
		return false, err
	}
	if !sameSDKDirectory(dir, info) {
		a.removeSessionGrantedDirsLocked([]string{dir})
		return false, fmt.Errorf("the approved directory changed during publication")
	}
	return true, nil
}
