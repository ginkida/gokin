package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/google/uuid"

	"gokin/internal/chat"
	"gokin/internal/fileutil"
	"gokin/internal/gitexec"
	"gokin/internal/securefs"
)

type sessionWorktreeOwner struct {
	ID           string                   `json:"id"`
	SessionID    string                   `json:"session_id"`
	Path         string                   `json:"path"`
	RepositoryID string                   `json:"repository_id"`
	CheckoutID   string                   `json:"checkout_id"`
	DirectoryID  string                   `json:"directory_id"`
	AdminID      string                   `json:"admin_id"`
	CommonID     string                   `json:"common_id"`
	Creation     gitexec.WorktreeCreation `json:"creation"`
}

func bindSessionWorktreeOwner(ctx context.Context, sessionID string, checkout gitexec.RegisteredWorktree, saved *chat.ActiveWorktree, created gitexec.CreatedWorktree) (gitexec.CreatedWorktree, error) {
	fresh := created.Owns(checkout)
	if !fresh && saved.OwnershipID == "" {
		return gitexec.CreatedWorktree{}, nil
	}
	if err := ctx.Err(); err != nil {
		return gitexec.CreatedWorktree{}, err
	}
	if err := chat.ValidateSessionID(sessionID); err != nil {
		return gitexec.CreatedWorktree{}, err
	}
	store, err := securefs.WorktreeOwnerStorageDir()
	if err != nil {
		return gitexec.CreatedWorktree{}, err
	}
	adminID, adminErr := chat.WorktreeDirectoryIdentity(checkout.AdminDir)
	commonID, commonErr := chat.WorktreeDirectoryIdentity(checkout.CommonDir)
	directoryID, directoryErr := chat.WorktreeDirectoryIdentity(checkout.Path)
	if err := errors.Join(adminErr, commonErr, directoryErr); err != nil {
		return gitexec.CreatedWorktree{}, err
	}
	if directoryID != saved.DirectoryID {
		return gitexec.CreatedWorktree{}, errors.New("worktree directory changed before binding its owner")
	}
	name := fmt.Sprintf("%x.json", sha256.Sum256([]byte(sessionID)))
	expected := sessionWorktreeOwner{
		ID: saved.OwnershipID, SessionID: sessionID, Path: saved.Path,
		RepositoryID: saved.RepositoryID, CheckoutID: saved.CheckoutID, DirectoryID: saved.DirectoryID,
		AdminID: adminID, CommonID: commonID,
	}
	if fresh {
		expected.ID = uuid.NewString()
		expected.Creation = created.Creation()
		data, err := json.Marshal(expected)
		if err != nil {
			return gitexec.CreatedWorktree{}, err
		}
		if err := securefs.EnsurePrivateDir(store); err != nil {
			return gitexec.CreatedWorktree{}, err
		}
		dir, err := securefs.OpenCanonicalRoot(store)
		if err != nil {
			return gitexec.CreatedWorktree{}, err
		}
		defer dir.Close()
		if err := fileutil.AtomicWriteInRoot(dir, name, data, 0600, func() error {
			if !created.Owns(checkout) {
				return errors.New("worktree changed before recording its owner")
			}
			return ctx.Err()
		}); err != nil {
			return gitexec.CreatedWorktree{}, err
		}
		saved.OwnershipID = expected.ID
		return created, nil
	}

	var record sessionWorktreeOwner
	data, err := securefs.ReadPrivateFile(filepath.Join(store, name), 4096)
	if err == nil {
		err = json.Unmarshal(data, &record)
	}
	expected.Creation = record.Creation
	if err != nil || record != expected || record.DirectoryID == "" || record.Creation.Branch != "worktree-"+filepath.Base(checkout.Path) {
		saved.OwnershipID = ""
		return gitexec.CreatedWorktree{}, nil
	}
	ctx, cancel := worktreeGitContext(ctx)
	defer cancel()
	restored, err := gitexec.RestoreCreatedWorktree(ctx, checkout, record.Creation)
	if err != nil {
		saved.OwnershipID = ""
		return gitexec.CreatedWorktree{}, nil
	}
	currentRootID, rootErr := chat.WorktreeDirectoryIdentity(checkout.Path)
	currentAdminID, adminErr := chat.WorktreeDirectoryIdentity(checkout.AdminDir)
	currentCommonID, commonErr := chat.WorktreeDirectoryIdentity(checkout.CommonDir)
	if errors.Join(rootErr, adminErr, commonErr) != nil || currentRootID != expected.DirectoryID ||
		currentAdminID != expected.AdminID || currentCommonID != expected.CommonID || !restored.Owns(checkout) {
		return gitexec.CreatedWorktree{}, errors.New("worktree changed while restoring its owner")
	}
	return restored, nil
}
