package chat

import "path/filepath"

// ActiveWorktree records a mid-session checkout independently of the
// launch workspace used to find the transcript and restore ExitWorktree.
type ActiveWorktree struct {
	Path             string `json:"path"`
	RepositoryID     string `json:"repository_id"`
	CheckoutID       string `json:"checkout_id"`
	DirectoryID      string `json:"directory_id,omitempty"`
	OwnershipID      string `json:"ownership_id,omitempty"`
	ShellDir         string `json:"shell_dir,omitempty"`
	OriginalShellDir string `json:"original_shell_dir,omitempty"`
}

func cloneActiveWorktree(binding *ActiveWorktree) *ActiveWorktree {
	if binding == nil {
		return nil
	}
	copy := *binding
	return &copy
}

func (s *Session) ActiveWorktree() *ActiveWorktree {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return cloneActiveWorktree(s.activeWorktree)
}

func (s *Session) SetActiveWorktree(binding *ActiveWorktree) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !sameActiveWorktree(s.activeWorktree, binding) {
		s.toolCheckpoints = nil
		s.pendingRecoveries = nil
	}
	s.activeWorktree = cloneActiveWorktree(binding)
}

func sameActiveWorktree(first, second *ActiveWorktree) bool {
	if first == nil || second == nil {
		return first == second
	}
	return first.Path == second.Path && first.RepositoryID == second.RepositoryID &&
		first.CheckoutID == second.CheckoutID && first.DirectoryID == second.DirectoryID
}

func (s *Session) UpdateActiveWorktreeShellDirectory(dir string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.activeWorktree == nil || !filepath.IsAbs(dir) {
		return
	}
	if rel, err := filepath.Rel(s.activeWorktree.Path, dir); err == nil && filepath.IsLocal(rel) {
		s.activeWorktree.ShellDir = dir
	}
}
