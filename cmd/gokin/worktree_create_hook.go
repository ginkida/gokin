package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"

	"gokin/internal/chat"
	"gokin/internal/claudesources"
	"gokin/internal/config"
	"gokin/internal/git"
	"gokin/internal/gitexec"
	"gokin/internal/hooks"
	"gokin/internal/securefs"
)

func launchWorktreeWithHooks(ctx context.Context, cwd, name string, sources claudesources.Selection, flags claudesources.FlagSettings, flagHooks *hooks.ClaudeFlagHooks, cfg *config.Config, preserveExisting, background bool) (string, bool, error) {
	return launchWorktreeWithHooksAndOwnership(ctx, cwd, name, sources, flags, flagHooks, cfg, preserveExisting, background, nil)
}

func launchWorktreeWithHooksAndOwnership(ctx context.Context, cwd, name string, sources claudesources.Selection, flags claudesources.FlagSettings, flagHooks *hooks.ClaudeFlagHooks, cfg *config.Config, preserveExisting, background bool, created *gitexec.CreatedWorktree) (string, bool, error) {
	if cfg.Bare {
		path, err := launchConfiguredWorktree(ctx, cwd, name, sources, flags, true, preserveExisting, background, created)
		return path, false, err
	}
	hookName := name
	if hookName == "" {
		hookName = "session-" + uuid.NewString()[:12]
	}
	manager, err := worktreeHookManager(cwd, sources, flagHooks, cfg)
	if err != nil {
		return "", false, err
	}
	path, err := manager.CreateWorktree(ctx, cwd, hookName)
	if err != nil {
		return "", false, fmt.Errorf("WorktreeCreate: %w", err)
	}
	if path == "" {
		path, err = launchConfiguredWorktree(ctx, cwd, name, sources, flags, false, preserveExisting, background, created)
		return path, false, err
	}
	path, err = resolveLaunchWorktreeHookPath(ctx, cwd, path)
	return path, err == nil, err
}

func worktreeHookManager(cwd string, sources claudesources.Selection, flagHooks *hooks.ClaudeFlagHooks, cfg *config.Config) (*hooks.Manager, error) {
	manager := hooks.NewManager(cfg.Hooks.Enabled, cwd)
	manager.ConfigureClaudeFlagHooks(flagHooks)
	userDir, err := hooks.ClaudeUserSettingsDir()
	if err != nil {
		return nil, err
	}
	manager.ConfigureClaudeManagedSettings(hooks.ClaudeManagedSettingsDir())
	manager.ConfigureClaudeSettingSources(sources)
	if noPlugins || os.Getenv("GOKIN_NO_PLUGINS") == "1" {
		if len(pluginDirs) != 0 {
			return nil, fmt.Errorf("--plugin-dir cannot be combined with --no-plugins")
		}
		manager.DisableClaudePlugins()
	} else {
		manager.ConfigureClaudePlugins(pluginDirs)
	}
	manager.ConfigureClaudeSettings(cwd, userDir, hooks.IsWorkspaceTrusted(cwd, cfg.Hooks.TrustedWorkspaces))
	return manager, nil
}

func resolveLaunchWorktreeHookPath(ctx context.Context, cwd, path string) (string, error) {
	if !filepath.IsAbs(path) {
		path = filepath.Join(cwd, path)
	} else if filepath.Clean(path) != path {
		return "", fmt.Errorf("WorktreeCreate path %q must be normalized", path)
	}
	project, err := filepath.EvalSymlinks(cwd)
	if err != nil {
		return "", err
	}
	inGit, err := git.CheckGitRepo(ctx, project)
	if err != nil {
		return "", err
	}
	protected := []string{project}
	if inGit {
		top, common, err := gitexec.WorktreeRepository(ctx, project)
		if err != nil {
			return "", err
		}
		protected = append(protected, top, filepath.Dir(common))
	}
	resolved, err := resolveLaunchWorktreeComponents(path, protected)
	if err != nil {
		return "", fmt.Errorf("WorktreeCreate path %q: %w", path, err)
	}
	info, err := os.Stat(resolved)
	if err != nil || !info.IsDir() {
		return "", fmt.Errorf("WorktreeCreate path %q is not a directory", path)
	}
	for _, root := range protected {
		if pathContains(resolved, root) {
			return "", fmt.Errorf("WorktreeCreate path %q contains the launch checkout", path)
		}
	}
	inGit, err = git.CheckGitRepo(ctx, resolved)
	if err != nil {
		return "", err
	}
	if inGit {
		top, _, err := gitexec.WorktreeRepository(ctx, resolved)
		if err != nil || top != resolved {
			return "", fmt.Errorf("WorktreeCreate path %q is inside another Git checkout", path)
		}
	}
	return resolved, nil
}

func resolveLaunchWorktreeComponents(path string, protected []string) (string, error) {
	volume := filepath.VolumeName(path)
	current := volume + string(filepath.Separator)
	for component := range strings.SplitSeq(strings.TrimPrefix(path[len(volume):], string(filepath.Separator)), string(filepath.Separator)) {
		next := filepath.Join(current, component)
		info, err := os.Lstat(next)
		if err != nil {
			return "", err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			for _, root := range protected {
				if pathContains(root, current) {
					return "", fmt.Errorf("symlink %q is inside the launch checkout", next)
				}
			}
			next, err = filepath.EvalSymlinks(next)
			if err != nil {
				return "", err
			}
		}
		current = next
	}
	return current, nil
}

func pathContains(parent, child string) bool {
	relative, err := filepath.Rel(parent, child)
	return err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

func loadSavedHookWorktree(launchDir, sessionID string) (*chat.SessionState, error) {
	history, err := chat.NewHistoryManager()
	if err != nil {
		return nil, err
	}
	state, err := history.LoadFull(sessionID)
	if err != nil {
		return nil, err
	}
	if state.ID != sessionID || !state.HookWorktree.MatchesLaunch(launchDir) {
		return nil, fmt.Errorf("session is not bound to a worktree launched from this directory")
	}
	return state, nil
}

func verifySavedHookCheckout(ctx context.Context, launchDir, checkout string) error {
	path, err := resolveLaunchWorktreeHookPath(ctx, launchDir, checkout)
	if err != nil || path != checkout {
		return fmt.Errorf("could not verify the saved hook-created worktree")
	}
	return nil
}

func missingHookCheckout(path string) bool {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return false
	}
	// Verify the closest existing ancestor and recheck the first missing
	// component through its directory handle.
	for candidate := path; ; candidate = filepath.Dir(candidate) {
		_, err := os.Lstat(candidate)
		if err == nil {
			if candidate == path {
				return false
			}
			root, err := securefs.OpenCanonicalRoot(candidate)
			if err != nil {
				return false
			}
			defer root.Close()
			relative, err := filepath.Rel(candidate, path)
			if err != nil {
				return false
			}
			child, _, _ := strings.Cut(relative, string(filepath.Separator))
			_, err = root.Lstat(child)
			return errors.Is(err, os.ErrNotExist)
		}
		if !errors.Is(err, os.ErrNotExist) || filepath.Dir(candidate) == candidate {
			return false
		}
	}
}
