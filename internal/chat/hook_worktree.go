package chat

import (
	"fmt"
	"path/filepath"

	"gokin/internal/securefs"
)

// HookWorktreeBinding authorizes exact-ID resume from the original launch
// directory. The checkout path is recorded separately in SessionState.WorkDir.
type HookWorktreeBinding struct {
	LaunchDir        string `json:"launch_dir"`
	LaunchIdentity   string `json:"launch_identity"`
	CheckoutIdentity string `json:"checkout_identity"`
}

func NewHookWorktreeBinding(launchDir, checkout string) (*HookWorktreeBinding, error) {
	launchDir, err := filepath.EvalSymlinks(launchDir)
	if err != nil {
		return nil, err
	}
	launchID, err := WorktreeDirectoryIdentity(launchDir)
	if err != nil {
		return nil, err
	}
	checkoutID, err := WorktreeDirectoryIdentity(checkout)
	if err != nil {
		return nil, err
	}
	return &HookWorktreeBinding{LaunchDir: launchDir, LaunchIdentity: launchID, CheckoutIdentity: checkoutID}, nil
}

func (b *HookWorktreeBinding) MatchesLaunch(cwd string) bool {
	if b == nil {
		return false
	}
	path, err := filepath.EvalSymlinks(cwd)
	if err != nil || path != b.LaunchDir {
		return false
	}
	id, err := WorktreeDirectoryIdentity(path)
	return err == nil && id == b.LaunchIdentity
}

func (b *HookWorktreeBinding) MatchesCheckout(cwd string) bool {
	id, err := WorktreeDirectoryIdentity(cwd)
	return err == nil && id == b.CheckoutIdentity
}

// WorktreeDirectoryIdentity identifies a canonical directory across process restarts.
func WorktreeDirectoryIdentity(path string) (string, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return "", fmt.Errorf("worktree binding requires a canonical directory: %s", path)
	}
	root, err := securefs.OpenCanonicalRoot(path)
	if err != nil {
		return "", err
	}
	defer root.Close()
	f, err := root.Open(".")
	if err != nil {
		return "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	return openDirectoryIdentity(f, info)
}
