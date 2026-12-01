package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"

	"gokin/internal/chat"
	"gokin/internal/gitexec"
	"gokin/internal/securefs"
)

const worktreeRepositoryIDFile = "gokin-repository-id"

func readWorktreeRepositoryID(common string) string {
	return readWorktreeIdentifier(common, worktreeRepositoryIDFile)
}

func readWorktreeIdentifier(directory, filename string) string {
	data, err := securefs.ReadPrivateFile(filepath.Join(directory, filename), 64)
	if err != nil {
		return ""
	}
	id := strings.TrimSuffix(string(data), "\n")
	if parsed, err := uuid.Parse(id); err != nil || parsed.String() != id {
		return ""
	}
	return id
}

func sessionWorktreeRepositoryID(ctx context.Context, cwd string) string {
	admin, common, err := gitexec.LinkedWorktreeDirectories(cwd)
	if err != nil || admin == "" || filepath.Dir(cwd) != managedWorktreeDir(common) || verifyManagedWorktree(cwd, common) != nil {
		return ""
	}
	return ensureWorktreeIdentifier(ctx, common, worktreeRepositoryIDFile)
}

func ensureWorktreeIdentifier(ctx context.Context, directory, filename string) string {
	if id := readWorktreeIdentifier(directory, filename); id != "" || ctx.Err() != nil {
		return id
	}
	root, err := securefs.OpenCanonicalRoot(directory)
	if err != nil {
		return ""
	}
	defer root.Close()
	id := uuid.NewString()
	staged := "." + filename + "-" + id
	file, err := root.OpenFile(staged, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return ""
	}
	defer root.Remove(staged)
	_, writeErr := file.WriteString(id + "\n")
	if err := errors.Join(writeErr, file.Sync(), file.Close()); err != nil {
		return ""
	}
	if err := root.Link(staged, filename); errors.Is(err, os.ErrExist) {
		return readWorktreeIdentifier(directory, filename)
	} else if err != nil {
		return ""
	}
	return id
}

// A missing worktree can only relocate a transcript that was explicitly
// bound to this Git repository. Symlinks, replacements and unreadable
// entries must not be mistaken for a deleted worktree.
func removedSessionWorktree(ctx context.Context, cwd string, state *chat.SessionState) bool {
	if state == nil || state.WorktreeRepositoryID == "" || state.WorkDir == "" {
		return false
	}
	ctx, cancel := worktreeGitContext(ctx)
	defer cancel()
	top, common, err := gitexec.WorktreeRepository(ctx, cwd)
	if err != nil || top != filepath.Dir(common) || filepath.Dir(state.WorkDir) != managedWorktreeDir(common) ||
		state.WorkDir != filepath.Clean(state.WorkDir) || readWorktreeRepositoryID(common) != state.WorktreeRepositoryID {
		return false
	}
	root, err := securefs.OpenCanonicalRoot(top)
	if err != nil {
		return false
	}
	defer root.Close()
	for _, path := range []string{".claude", filepath.Join(".claude", "worktrees")} {
		info, err := root.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			return true
		}
		if err != nil || !info.IsDir() {
			return false
		}
	}
	_, err = root.Lstat(filepath.Join(".claude", "worktrees", filepath.Base(state.WorkDir)))
	return errors.Is(err, os.ErrNotExist)
}

const activeCheckoutIDFile = "gokin-session-checkout-id"

func identifyActiveWorktree(ctx context.Context, checkout gitexec.RegisteredWorktree) (*chat.ActiveWorktree, error) {
	repoID := ensureWorktreeIdentifier(ctx, checkout.CommonDir, worktreeRepositoryIDFile)
	checkoutID := ensureWorktreeIdentifier(ctx, checkout.AdminDir, activeCheckoutIDFile)
	if repoID == "" || checkoutID == "" {
		return nil, errors.New("could not persist active worktree identity")
	}
	directoryID, err := chat.WorktreeDirectoryIdentity(checkout.Path)
	if err != nil {
		return nil, err
	}
	return &chat.ActiveWorktree{Path: checkout.Path, RepositoryID: repoID, CheckoutID: checkoutID, DirectoryID: directoryID}, nil
}

// validateActiveWorktree distinguishes a missing directory, which allows an
// origin fallback, from a replacement or unreadable registration.
func validateActiveWorktree(ctx context.Context, launchDir string, saved *chat.ActiveWorktree) (gitexec.RegisteredWorktree, bool, error) {
	invalid := func() (gitexec.RegisteredWorktree, bool, error) {
		return gitexec.RegisteredWorktree{}, false, errors.New("could not verify the saved active worktree identity")
	}
	if saved == nil || saved.Path != filepath.Clean(saved.Path) || !filepath.IsAbs(saved.Path) ||
		saved.RepositoryID == "" || saved.CheckoutID == "" {
		return invalid()
	}
	ctx, cancel := worktreeGitContext(ctx)
	defer cancel()
	_, common, err := gitexec.WorktreeRepository(ctx, launchDir)
	if err != nil || readWorktreeRepositoryID(common) != saved.RepositoryID {
		return invalid()
	}
	managed := managedWorktreeDir(common)
	rel, err := filepath.Rel(managed, saved.Path)
	if err != nil || rel == "." || !filepath.IsLocal(rel) {
		return invalid()
	}
	root, err := securefs.OpenCanonicalRoot(filepath.Dir(common))
	if err != nil {
		return invalid()
	}
	defer root.Close()
	var walked string
	for component := range strings.SplitSeq(filepath.Join(".claude", "worktrees", rel), string(filepath.Separator)) {
		walked = filepath.Join(walked, component)
		info, err := root.Lstat(walked)
		if errors.Is(err, os.ErrNotExist) {
			return gitexec.RegisteredWorktree{}, true, nil
		}
		if err != nil || !info.IsDir() {
			return invalid()
		}
	}
	checkout, err := gitexec.ResolveWorktreeEntry(ctx, launchDir, "", saved.Path)
	if err != nil || checkout.CommonDir != common || readWorktreeIdentifier(checkout.AdminDir, activeCheckoutIDFile) != saved.CheckoutID {
		return invalid()
	}
	if saved.DirectoryID != "" {
		identity, err := chat.WorktreeDirectoryIdentity(checkout.Path)
		if err != nil || identity != saved.DirectoryID {
			return invalid()
		}
	}
	return checkout, false, nil
}

func launchDirForActiveWorktree(ctx context.Context, cwd, sessionID string) (string, error) {
	history, err := chat.NewHistoryManager()
	if err != nil {
		return "", nil
	}
	state, err := history.LoadFull(sessionID)
	if err != nil || state == nil || state.ID != sessionID || state.ActiveWorktree == nil {
		return "", nil
	}
	if !filepath.IsAbs(state.WorkDir) || filepath.Clean(state.WorkDir) != state.WorkDir {
		return "", nil
	}
	ctx, cancel := worktreeGitContext(ctx)
	defer cancel()
	top, common, err := gitexec.WorktreeRepository(ctx, cwd)
	if err != nil || state.ActiveWorktree.RepositoryID == "" ||
		readWorktreeRepositoryID(common) != state.ActiveWorktree.RepositoryID ||
		(top != state.ActiveWorktree.Path && top != filepath.Dir(common)) {
		return "", nil
	}
	_, missing, err := validateActiveWorktree(ctx, state.WorkDir, state.ActiveWorktree)
	if err != nil {
		return "", err
	}
	if missing {
		return "", errors.New("saved active worktree disappeared")
	}
	return state.WorkDir, nil
}
