package gitexec

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLargeWorktreeDiscardRechecksAllFileBytes(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repo, checkout := filepath.Join(root, "repo"), filepath.Join(root, "checkout")
	makeWorktreeFixtureRepository(t, repo)
	base := fixtureGit(t, repo, "rev-parse", "HEAD")
	const branch = "worktree-large"
	fixtureGit(t, repo, "worktree", "add", "-qb", branch, checkout, base)
	owned, err := IdentifyCreatedWorktree(t.Context(), checkout, filepath.Join(repo, ".git"), base, branch)
	if err != nil {
		t.Fatal(err)
	}
	bulk := filepath.Join(checkout, "bulk")
	if err := os.Mkdir(bulk, 0700); err != nil {
		t.Fatal(err)
	}
	const files = 10020
	for n := range files {
		if err := os.WriteFile(filepath.Join(bulk, fmt.Sprintf("file-%05d", n)), []byte("fixture\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(checkout, "large.bin")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	const size = 80 << 20
	if err := file.Truncate(size); err != nil {
		_ = file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	preview, err := owned.PreviewDiscard(t.Context())
	if err != nil || preview.Summary.Files != files+1 {
		t.Fatalf("large preview = %+v, %v", preview.Summary, err)
	}
	approval := func() bool { return true }
	expired, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	if result, err := owned.RemoveDiscarded(expired, preview, approval); !errors.Is(err, context.DeadlineExceeded) || result.Removed {
		t.Fatalf("expired discard = %+v, %v", result, err)
	}
	file, err = os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, writeErr := file.WriteAt([]byte{1}, size-1)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		t.Fatal(err)
	}
	if result, err := owned.RemoveDiscarded(t.Context(), preview, approval); err == nil || result.Removed {
		t.Fatalf("discard accepted changed final byte: %+v, %v", result, err)
	}
	preview, err = owned.PreviewDiscard(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if result, err := owned.RemoveDiscarded(t.Context(), preview, approval); err != nil || !result.Removed || !result.BranchRemoved {
		t.Fatalf("approved large discard = %+v, %v", result, err)
	}
}

func TestDiscardFileReaderChecksCancellationBetweenReads(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	reader := discardFileReader{ctx: ctx, file: strings.NewReader("firstsecond")}
	buffer := make([]byte, 5)
	if count, err := reader.Read(buffer); err != nil || count != len(buffer) || string(buffer) != "first" {
		t.Fatalf("initial read = %d, %q, %v", count, buffer, err)
	}
	cancel()
	if count, err := reader.Read(buffer); count != 0 || !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled read = %d, %v", count, err)
	}
}
