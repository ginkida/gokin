package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"

	"gokin/internal/chat"
	"gokin/internal/git"
	"gokin/internal/gitexec"
	"gokin/internal/hooks"
)

func createHookWorktree(ctx context.Context, manager *hooks.Manager, launchDir string) (*isolatedWorkspace, error) {
	if manager == nil {
		return nil, nil
	}
	info := hooks.RuntimeInfoFromContext(ctx)
	if info.SessionID != "" && info.TranscriptPath == "" {
		if path, err := chat.SessionSnapshotPath(info.SessionID); err == nil {
			info.TranscriptPath = path
			ctx = hooks.ContextWithRuntimeInfo(ctx, info)
		}
	}
	path, err := manager.CreateWorktree(ctx, launchDir, "agent-"+uuid.NewString()[:12])
	if err != nil || path == "" {
		return nil, err
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(launchDir, path)
	}
	path, err = filepath.EvalSymlinks(path)
	if err != nil {
		return nil, fmt.Errorf("resolve WorktreeCreate directory: %w", err)
	}
	return validateHookWorktree(ctx, launchDir, path)
}

func validateHookWorktree(ctx context.Context, launchDir, path string) (*isolatedWorkspace, error) {
	canonical, err := filepath.EvalSymlinks(path)
	if err != nil || canonical != path {
		return nil, fmt.Errorf("WorktreeCreate path %q must be a real, normalized directory", path)
	}
	info, err := os.Stat(path)
	if err != nil || !info.IsDir() {
		return nil, fmt.Errorf("WorktreeCreate path %q is not a directory", path)
	}
	protected, err := filepath.EvalSymlinks(launchDir)
	if err != nil {
		return nil, err
	}
	inGit, err := git.CheckGitRepo(ctx, protected)
	if err != nil {
		return nil, err
	}
	if inGit {
		top, common, err := gitexec.WorktreeRepository(ctx, protected)
		if err != nil {
			return nil, fmt.Errorf("identify the WorktreeCreate launch checkout: %w", err)
		}
		if containsCheckout(path, top) || containsCheckout(path, filepath.Dir(common)) {
			return nil, fmt.Errorf("WorktreeCreate returned a path containing the protected checkout")
		}
	}
	if containsCheckout(path, protected) {
		return nil, fmt.Errorf("WorktreeCreate returned a path containing the launch directory")
	}
	inGit, err = git.CheckGitRepo(ctx, path)
	if err != nil {
		return nil, err
	}
	if inGit {
		top, _, err := gitexec.WorktreeRepository(ctx, path)
		if err != nil || top != path {
			return nil, fmt.Errorf("WorktreeCreate path %q is inside another Git checkout", path)
		}
	} else if containsCheckout(protected, path) {
		return nil, fmt.Errorf("WorktreeCreate path %q is inside the launch directory", path)
	}
	return &isolatedWorkspace{Root: path, BaseRoot: launchDir, Strategy: "hook_worktree", keepChanges: true}, nil
}

func containsCheckout(parent, child string) bool {
	relative, err := filepath.Rel(parent, child)
	return err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}
