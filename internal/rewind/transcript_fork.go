package rewind

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"gokin/internal/chat"
	"gokin/internal/fileutil"
)

// ArchiveForkTranscript writes a new journal containing only the transcript
// prefix. The caller owns the new session lease and rolls back the archive
// if publishing the session snapshot fails.
func ArchiveForkTranscript(fork *chat.SessionState, history, window []chat.SerializedContent) ([]chat.SerializedContent, func() error, error) {
	if err := chat.ValidateSessionID(fork.ID); err != nil {
		return nil, nil, err
	}
	root, err := chat.RewindStorageDir()
	if err != nil {
		return nil, nil, err
	}
	workDir, err := filepath.EvalSymlinks(fork.WorkDir)
	if errors.Is(err, os.ErrNotExist) {
		workDir = filepath.Clean(fork.WorkDir)
	} else if err != nil {
		return nil, nil, err
	}
	if err := fileutil.EnsurePrivateDir(root); err != nil {
		return nil, nil, err
	}
	dir := filepath.Join(root, fork.ID)
	if err := os.Mkdir(dir, 0700); err != nil {
		return nil, nil, fmt.Errorf("create fork journal: %w", err)
	}
	cleanup := func() error { return os.RemoveAll(dir) }
	store := &Store{dir: dir, doc: index{Version: 1, SessionID: fork.ID, WorkDir: workDir}}
	compacted, err := store.ArchiveCompaction(history, window)
	if err != nil {
		return nil, nil, errors.Join(err, cleanup())
	}
	return compacted, cleanup, nil
}
