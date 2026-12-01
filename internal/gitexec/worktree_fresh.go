package gitexec

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gokin/internal/fileutil"
	"gokin/internal/securefs"
)

const (
	worktreeFetchStamp = "gokin-worktree-fetch"
	worktreeFetchAge   = 24 * time.Hour
	worktreeFetchLimit = 5 * time.Second
)

func FreshWorktreeBase(ctx context.Context, top, common string) string {
	cached := cachedWorktreeBase(ctx, top)
	fallback := "HEAD"
	if cached != "" {
		fallback = cached
	}
	fetchCtx, cancel := context.WithTimeout(ctx, worktreeFetchLimit)
	defer cancel()
	origin, err := WorktreeOriginURL(fetchCtx, top)
	if err != nil {
		return fallback
	}
	digest := sha256.Sum256([]byte(origin))
	stamp := []byte(hex.EncodeToString(digest[:]) + "\n")
	if cached != "" && worktreeFetchRecent(top, common, stamp) {
		return fallback
	}
	if commit := reFreshWorktreeBase(fetchCtx, top, common, origin, stamp); commit != "" {
		return commit
	}
	return fallback
}

func cachedWorktreeBase(ctx context.Context, top string) string {
	ref, err := RunWorktreeGit(ctx, top, "symbolic-ref", "--quiet", "refs/remotes/origin/HEAD")
	if err != nil || !strings.HasPrefix(ref, "refs/remotes/origin/") {
		return ""
	}
	commit, _ := RunWorktreeGit(ctx, top, "rev-parse", "--verify", ref+"^{commit}")
	return commit
}

func worktreeFetchRecent(top, common string, stamp []byte) bool {
	// A manual fetch in the launch checkout or the main checkout also
	// counts. Use Git's own fetch record without rewriting it.
	admin, _, _ := LinkedWorktreeDirectories(top)
	if recentWorktreeFetchFile(filepath.Join(common, "FETCH_HEAD")) ||
		admin != "" && recentWorktreeFetchFile(filepath.Join(admin, "FETCH_HEAD")) {
		return true
	}
	path := filepath.Join(common, worktreeFetchStamp)
	if !recentWorktreeFetchFile(path) {
		return false
	}
	value, err := securefs.ReadResolvedRegularFile(path, int64(len(stamp)))
	return err == nil && bytes.Equal(value, stamp)
}

func recentWorktreeFetchFile(path string) bool {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	age := time.Since(info.ModTime())
	return age >= 0 && age < worktreeFetchAge
}

func reFreshWorktreeBase(ctx context.Context, top, common, origin string, stamp []byte) string {
	transport, err := OpenWorktreeOrigin(ctx, top, common)
	if err != nil {
		return ""
	}
	defer transport.Close()
	refs, err := transport.Run("ls-remote", "--symref", "--exit-code", "--", origin, "HEAD")
	if err != nil {
		return ""
	}
	var branch string
	for line := range strings.SplitSeq(refs, "\n") {
		if left, right, ok := strings.Cut(line, "\t"); ok && right == "HEAD" {
			if ref, ok := strings.CutPrefix(left, "ref: refs/heads/"); ok {
				branch = ref
				break
			}
		}
	}
	if branch == "" || branch == "HEAD" {
		return ""
	}
	tracking := "refs/remotes/origin/" + branch
	if _, err := RunWorktreeGit(ctx, top, "check-ref-format", tracking); err != nil {
		return ""
	}
	before, _ := RunWorktreeGit(ctx, top, "rev-parse", "--verify", tracking)
	commit, err := transport.Fetch(origin, "refs/heads/"+branch)
	if err != nil {
		return ""
	}
	if current, err := WorktreeOriginURL(ctx, top); err != nil || current != origin {
		return ""
	}
	if before == "" {
		before = strings.Repeat("0", len(commit))
	}
	// Do not overwrite a concurrent fetch of the same tracking ref.
	if _, err := RunWorktreeGit(ctx, top, "update-ref", "--no-deref", tracking, commit, before); err != nil {
		return cachedWorktreeBase(ctx, top)
	}
	if _, err := RunWorktreeGit(ctx, top, "symbolic-ref", "refs/remotes/origin/HEAD", tracking); err != nil {
		return commit
	}
	if root, err := securefs.OpenCanonicalRoot(common); err == nil {
		defer root.Close()
		_ = fileutil.AtomicWriteInRoot(root, worktreeFetchStamp, stamp, 0600, ctx.Err)
	}
	return commit
}
