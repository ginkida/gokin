package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"gokin/internal/claudesources"
	"gokin/internal/fileutil"
	"gokin/internal/git"
	"gokin/internal/gitexec"
	"gokin/internal/logging"
	"gokin/internal/securefs"
	"gokin/internal/tools"
)

const (
	// Workspace git operations touch shared repository metadata and must never
	// pin an agent forever on a stale lock/helper process.
	worktreePrepareTimeout = 2 * time.Minute
	worktreeRemoveTimeout  = 30 * time.Second
	workspaceGitTimeout    = 5 * time.Minute
)

// Agent workers can finish together. Keep a parent index preflight and its
// apply adjacent so another apply-back cannot invalidate the merge check.
var workspaceApplyMu sync.Mutex

var errWorkspaceIncludes = errors.New("failed to apply .worktreeinclude")

type workspaceIsolationMode string

const (
	workspaceIsolationDisabled  workspaceIsolationMode = ""
	workspaceIsolationReadOnly  workspaceIsolationMode = "read_only"
	workspaceIsolationApplyBack workspaceIsolationMode = "apply_back"
	workspaceIsolationWorktree  workspaceIsolationMode = "worktree"
)

type isolatedWorkspaceApplyBackResult struct {
	Mode         string
	ChangedFiles []string
	PatchBytes   int
}

type WorkspaceChangePreview struct {
	FilePath   string
	OldContent string
	NewContent string
	IsNewFile  bool
}

type isolatedWorkspace struct {
	Root               string
	BaseRoot           string
	BaseCommit         string
	Strategy           string
	ApplyBackOnSuccess bool
	keepChanges        bool
	lock               *agentWorktreeLock
	cleanup            func() error
}

func (w *isolatedWorkspace) Cleanup() error {
	if w == nil || w.cleanup == nil {
		return nil
	}
	if w.lock != nil {
		ctx, cancel := context.WithTimeout(context.Background(), worktreeRemoveTimeout)
		defer cancel()
		if err := w.lock.release(ctx); err != nil {
			return err
		}
		// Retain the OS lease until Git removes the registration. A resume
		// must not acquire a new Git lock between unlock and removal.
		defer w.closeWorktreeLease()
	}
	return w.cleanup()
}

func (w *isolatedWorkspace) closeWorktreeLease() {
	w.lock.lease.Release()
	w.lock = nil
}

func (w *isolatedWorkspace) releaseWorktreeLock() error {
	if w == nil || w.lock == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), worktreeRemoveTimeout)
	defer cancel()
	defer w.closeWorktreeLease()
	if err := w.lock.release(ctx); err != nil {
		return err
	}
	return w.lock.saveOwner()
}

func (a *Agent) abandonWorktreeLock() {
	if err := a.isolatedWorkspace.releaseWorktreeLock(); err != nil {
		logging.Warn("could not unlock abandoned subagent worktree", "agent_id", a.ID, "error", err)
	}
}

type agentWorktreeLock struct {
	checkout string
	common   string
	reason   string
	lease    *agentRunFileLease
}

const agentWorktreeLockPrefix = "gokin-subagent "
const agentWorktreeOwnerFile = "worktree-owner"
const agentWorktreeBaseFile = "worktree-base"

func newAgentWorktreeLock(checkout, common string) (*agentWorktreeLock, error) {
	parent := filepath.Dir(checkout)
	if err := securefs.EnsurePrivateDir(parent); err != nil {
		return nil, err
	}
	lease, err := acquireAgentFileLease(filepath.Join(parent, "worktree.lease"))
	if err != nil {
		return nil, err
	}
	return &agentWorktreeLock{checkout: checkout, common: common, lease: lease,
		reason: fmt.Sprintf("%spid=%d run=%s", agentWorktreeLockPrefix, os.Getpid(), uuid.NewString())}, nil
}

func (lock *agentWorktreeLock) saveOwner() error {
	return fileutil.AtomicWriteString(filepath.Join(filepath.Dir(lock.checkout), agentWorktreeOwnerFile), lock.reason+"\n", 0600)
}

func (lock *agentWorktreeLock) removeCheckoutMetadata() error {
	lock.lease.Release()
	parent := filepath.Dir(lock.checkout)
	for _, name := range []string{agentWorktreeOwnerFile, agentWorktreeBaseFile, "worktree.lease"} {
		if err := os.Remove(filepath.Join(parent, name)); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return os.Remove(parent)
}

func (lock *agentWorktreeLock) release(ctx context.Context) error {
	admin, common, err := gitexec.LinkedWorktreeDirectories(lock.checkout)
	if err != nil || common != lock.common {
		return fmt.Errorf("could not verify subagent worktree registration")
	}
	data, err := securefs.ReadRegularFile(filepath.Join(admin, "locked"), 4096)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || strings.TrimSuffix(string(data), "\n") != lock.reason {
		return fmt.Errorf("could not verify ownership of the subagent worktree lock")
	}
	_, err = gitexec.RunWorktreeGit(ctx, lock.checkout, "worktree", "unlock", "--", lock.checkout)
	return err
}

// A failed add can leave Git's lock before it writes the checkout's .git
// pointer. The unique reason identifies this registration without the pointer.
func (lock *agentWorktreeLock) removeFailedRegistration() error {
	worktrees := filepath.Join(lock.common, "worktrees")
	if _, err := os.Lstat(worktrees); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	root, err := securefs.OpenCanonicalRoot(worktrees)
	if err != nil {
		return err
	}
	defer root.Close()
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		name := entry.Name()
		before, err := root.Lstat(name)
		if err != nil || !before.IsDir() {
			continue
		}
		file, err := securefs.OpenRootRegularRead(worktrees, filepath.Join(name, "locked"))
		if err != nil {
			continue
		}
		reason, err := io.ReadAll(io.LimitReader(file, int64(len(lock.reason)+2)))
		_ = file.Close()
		if err != nil || strings.TrimSuffix(string(reason), "\n") != lock.reason {
			continue
		}
		current, err := root.Lstat(name)
		if err != nil || !os.SameFile(before, current) {
			return fmt.Errorf("subagent worktree registration changed during cleanup")
		}
		return root.RemoveAll(name)
	}
	return nil
}

func (w *isolatedWorkspace) ApplyBack() (*isolatedWorkspaceApplyBackResult, error) {
	if w == nil || !w.ApplyBackOnSuccess {
		return nil, nil
	}
	if strings.TrimSpace(w.BaseRoot) == "" {
		return nil, fmt.Errorf("isolated workspace is missing base root")
	}

	switch w.Strategy {
	case "git_worktree":
		return applyGitWorkspaceChangesForPaths(w.BaseRoot, w.Root, w.BaseCommit, nil)
	default:
		return nil, fmt.Errorf("apply-back not supported for %q strategy", w.Strategy)
	}
}

// ApplyBackFiles applies only the reviewed subset of an isolated workspace.
// An empty subset is a valid "apply nothing" decision and never falls back to
// ApplyBack's all-files behavior.
func (w *isolatedWorkspace) ApplyBackFiles(files []string) (*isolatedWorkspaceApplyBackResult, error) {
	if w == nil || !w.ApplyBackOnSuccess {
		return nil, nil
	}
	if strings.TrimSpace(w.BaseRoot) == "" {
		return nil, fmt.Errorf("isolated workspace is missing base root")
	}
	if len(files) == 0 {
		return &isolatedWorkspaceApplyBackResult{}, nil
	}

	switch w.Strategy {
	case "git_worktree":
		paths, err := normalizeWorkspaceApplyPaths(files)
		if err != nil {
			return nil, err
		}
		for i, path := range paths {
			paths[i] = ":(literal)" + path
		}
		return applyGitWorkspaceChangesForPaths(w.BaseRoot, w.Root, w.BaseCommit, paths)
	default:
		return nil, fmt.Errorf("selective apply-back not supported for %q strategy", w.Strategy)
	}
}

func (w *isolatedWorkspace) ChangePreviews() ([]WorkspaceChangePreview, error) {
	if w == nil {
		return nil, nil
	}
	if strings.TrimSpace(w.BaseRoot) == "" {
		return nil, fmt.Errorf("isolated workspace is missing base root")
	}

	switch w.Strategy {
	case "git_worktree":
		return collectGitWorkspaceChangePreviews(w.Root, w.BaseCommit)
	default:
		return nil, fmt.Errorf("change previews not supported for %q strategy", w.Strategy)
	}
}

func prepareIsolatedWorkspace(ctx context.Context, baseWorkDir string, mode workspaceIsolationMode, baseRef claudesources.WorktreeBaseRef) (*isolatedWorkspace, error) {
	root := strings.TrimSpace(baseWorkDir)
	if root == "" {
		return nil, fmt.Errorf("workDir is empty")
	}
	if ctx.Err() != nil {
		// Preserve workspace ownership for the cancelled-run cleanup path.
		// There is no model turn to prepare for, so skip remote refresh.
		ctx, baseRef = context.WithoutCancel(ctx), claudesources.WorktreeBaseHead
	}

	// Only explicit worktrees use the configured base. Implicit isolation
	// serves the current checkout and must avoid refreshing remote refs.
	switch mode {
	case workspaceIsolationWorktree:
		ws, err := prepareGitWorktreeWithCleanup(ctx, root, false, baseRef, false)
		if err != nil {
			return nil, err
		}
		return ws, nil
	case workspaceIsolationReadOnly:
		return prepareReadOnlyIsolatedWorkspace(ctx, root, claudesources.WorktreeBaseHead)
	case workspaceIsolationApplyBack:
		return prepareApplyBackWorkspace(ctx, root, claudesources.WorktreeBaseHead)
	default:
		return nil, fmt.Errorf("unsupported workspace isolation mode %q", mode)
	}
}

func prepareReadOnlyIsolatedWorkspace(ctx context.Context, root string, baseRef claudesources.WorktreeBaseRef) (*isolatedWorkspace, error) {
	isRepo, err := git.CheckGitRepo(ctx, root)
	if err != nil {
		return nil, err
	}
	if isRepo {
		ws, err := prepareGitWorktree(ctx, root, false, baseRef)
		if err == nil {
			return ws, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if errors.Is(err, errWorkspaceIncludes) {
			return nil, err
		}
		logging.Debug("failed to create git worktree, falling back to copy", "workdir", root, "error", err)
	}

	return prepareCopiedWorkspace(root)
}

func prepareApplyBackWorkspace(ctx context.Context, root string, baseRef claudesources.WorktreeBaseRef) (*isolatedWorkspace, error) {
	isRepo, err := git.CheckGitRepo(ctx, root)
	if err != nil {
		return nil, err
	}
	if !isRepo {
		// Confirmed non-repositories retain primary-workspace delegation. Probe
		// errors above still fail closed rather than silently dropping isolation.
		return nil, nil
	}
	return prepareGitWorktree(ctx, root, true, baseRef)
}

func prepareGitWorktree(ctx context.Context, baseWorkDir string, applyBackOnSuccess bool, baseRef claudesources.WorktreeBaseRef) (*isolatedWorkspace, error) {
	return prepareGitWorktreeWithCleanup(ctx, baseWorkDir, applyBackOnSuccess, baseRef, true)
}

func prepareGitWorktreeWithCleanup(ctx context.Context, baseWorkDir string, applyBackOnSuccess bool, baseRef claudesources.WorktreeBaseRef, forceRemoval bool) (*isolatedWorkspace, error) {
	parent, err := createWorkspaceTempDir("gokin-agent-worktree-*")
	if err != nil {
		return nil, err
	}
	worktreeDir := filepath.Join(parent, "workspace")
	ctx, cancel := context.WithTimeout(ctx, worktreePrepareTimeout)
	defer cancel()

	top, common, layoutErr := gitexec.WorktreeRepository(ctx, baseWorkDir)
	if layoutErr != nil && !forceRemoval {
		_ = os.Remove(parent)
		return nil, layoutErr
	}
	base := "HEAD"
	if layoutErr == nil && baseRef != claudesources.WorktreeBaseHead {
		base = gitexec.FreshWorktreeBase(ctx, top, common)
	}
	commit, err := gitexec.RunWorktreeGit(ctx, baseWorkDir, "rev-parse", "--verify", base+"^{commit}")
	if err != nil {
		_ = os.RemoveAll(parent)
		return nil, err
	}
	args := []string{"worktree", "add", "--detach"}
	var lock *agentWorktreeLock
	if !forceRemoval {
		lock, err = newAgentWorktreeLock(worktreeDir, common)
		if err != nil {
			_ = os.RemoveAll(parent)
			return nil, err
		}
		if err := lock.saveOwner(); err != nil {
			lock.lease.Release()
			_ = os.RemoveAll(parent)
			return nil, err
		}
		if err := fileutil.AtomicWriteString(filepath.Join(parent, agentWorktreeBaseFile), commit+"\n", 0600); err != nil {
			lock.lease.Release()
			_ = os.RemoveAll(parent)
			return nil, err
		}
		args = append(args, "--lock", "--reason", lock.reason)
	}
	keepLease := false
	defer func() {
		if lock != nil && !keepLease {
			lock.lease.Release()
		}
	}()
	if layoutErr == nil {
		args = append(args, "--no-checkout")
	}
	_, err = gitexec.RunWorktreeGit(ctx, baseWorkDir, append(args, "--", worktreeDir, commit)...)
	if err != nil && lock != nil {
		if cleanupErr := lock.removeFailedRegistration(); cleanupErr != nil {
			_ = os.RemoveAll(parent)
			return nil, fmt.Errorf("worktree add %s failed: %w; cleanup: %v", worktreeDir, err, cleanupErr)
		}
	}
	if err == nil && layoutErr == nil {
		err = gitexec.CheckoutWorktree(ctx, worktreeDir, common)
		if err == nil {
			if includeErr := gitexec.CopyWorktreeIncludes(ctx, filepath.Dir(common), worktreeDir, applyBackOnSuccess); includeErr != nil {
				err = fmt.Errorf("%w: %w", errWorkspaceIncludes, includeErr)
			}
		}
		if err != nil {
			cleanupCtx, stop := context.WithTimeout(context.Background(), worktreeRemoveTimeout)
			var cleanupErr error
			if lock != nil {
				cleanupErr = lock.release(cleanupCtx)
			}
			if cleanupErr == nil {
				_, cleanupErr = gitexec.RunWorktreeGit(cleanupCtx, baseWorkDir, "worktree", "remove", "--force", worktreeDir)
			}
			stop()
			if cleanupErr != nil {
				return nil, fmt.Errorf("checkout %s failed: %w; cleanup: %v", worktreeDir, err, cleanupErr)
			}
		}
	}
	if err != nil {
		_ = os.RemoveAll(parent)
		return nil, fmt.Errorf("could not prepare isolated worktree: %w", err)
	}
	if !forceRemoval {
		keepLease = true
		return explicitAgentWorktree(baseWorkDir, worktreeDir, commit, lock), nil
	}

	return &isolatedWorkspace{
		Root:               worktreeDir,
		BaseRoot:           baseWorkDir,
		BaseCommit:         commit,
		Strategy:           "git_worktree",
		ApplyBackOnSuccess: applyBackOnSuccess,
		cleanup: func() error {
			ctx, cancel := context.WithTimeout(context.Background(), worktreeRemoveTimeout)
			defer cancel()
			cmd := gitexec.CommandContext(ctx, "-C", baseWorkDir, "worktree", "remove", "--force", worktreeDir)
			tools.KillProcessGroupOnCancel(cmd)
			output, err := cmd.CombinedOutput()
			removeErr := os.RemoveAll(parent)
			if err != nil {
				if ctx.Err() == context.DeadlineExceeded {
					logging.Warn("git worktree remove timed out", "dir", worktreeDir, "timeout", worktreeRemoveTimeout)
					if removeErr != nil {
						return fmt.Errorf("git worktree remove timed out after %s; cleanup failed: %w", worktreeRemoveTimeout, removeErr)
					}
					return fmt.Errorf("git worktree remove timed out after %s", worktreeRemoveTimeout)
				}
				if removeErr != nil {
					return fmt.Errorf("git worktree remove failed: %s; cleanup failed: %w", strings.TrimSpace(string(output)), removeErr)
				}
				return fmt.Errorf("git worktree remove failed: %s", strings.TrimSpace(string(output)))
			}
			return removeErr
		},
	}, nil
}

func explicitAgentWorktree(baseWorkDir, checkout, commit string, lock *agentWorktreeLock) *isolatedWorkspace {
	return &isolatedWorkspace{
		Root: checkout, BaseRoot: baseWorkDir, BaseCommit: commit,
		Strategy: "git_worktree", keepChanges: true, lock: lock,
		cleanup: func() error {
			ctx, cancel := context.WithTimeout(context.Background(), worktreeRemoveTimeout)
			defer cancel()
			if _, err := gitexec.RunWorktreeGit(ctx, baseWorkDir, "worktree", "remove", "--", checkout); err != nil {
				return err
			}
			if lock != nil {
				return lock.removeCheckoutMetadata()
			}
			return os.Remove(filepath.Dir(checkout))
		},
	}
}

func restoreAgentWorktree(ctx context.Context, baseWorkDir string, state *agentWorktreeState) (*isolatedWorkspace, error) {
	if state.Path == "" {
		return nil, nil
	}
	if state.HookCreated {
		return validateHookWorktree(ctx, baseWorkDir, state.Path)
	}
	if !isSubagentWorktreePath(state.Path) {
		return nil, fmt.Errorf("invalid saved subagent worktree path")
	}
	if _, err := os.Lstat(state.Path); os.IsNotExist(err) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	if canonical, err := filepath.EvalSymlinks(state.Path); err != nil || canonical != state.Path {
		return nil, fmt.Errorf("saved subagent worktree must be a real directory")
	}
	_, common, err := gitexec.WorktreeRepository(ctx, baseWorkDir)
	if err != nil {
		return nil, err
	}
	admin, ownedCommon, err := gitexec.LinkedWorktreeDirectories(state.Path)
	if err != nil || ownedCommon != common {
		return nil, fmt.Errorf("saved subagent worktree is not registered in this repository")
	}
	lock, err := newAgentWorktreeLock(state.Path, common)
	if err != nil {
		return nil, fmt.Errorf("claim saved subagent worktree: %w", err)
	}
	keepLease := false
	defer func() {
		if !keepLease {
			lock.lease.Release()
		}
	}()
	currentAdmin, currentCommon, err := gitexec.LinkedWorktreeDirectories(state.Path)
	if err != nil || currentAdmin != admin || currentCommon != common {
		return nil, fmt.Errorf("saved subagent worktree registration changed")
	}
	if err := lock.recoverOwner(ctx, admin); err != nil {
		return nil, err
	}
	if err := lock.saveOwner(); err != nil {
		return nil, err
	}
	if _, err := gitexec.RunWorktreeGit(ctx, baseWorkDir, "worktree", "lock", "--reason", lock.reason, "--", state.Path); err != nil {
		return nil, fmt.Errorf("lock saved subagent worktree: %w", err)
	}
	keepLease = true
	return explicitAgentWorktree(baseWorkDir, state.Path, state.BaseCommit, lock), nil
}

func isSubagentWorktreePath(path string) bool {
	return filepath.IsAbs(path) && filepath.Clean(path) == path && filepath.Base(path) == "workspace" &&
		strings.HasPrefix(filepath.Base(filepath.Dir(path)), "gokin-agent-worktree-")
}

func (lock *agentWorktreeLock) recoverOwner(ctx context.Context, admin string) error {
	locked, err := securefs.ReadRegularFile(filepath.Join(admin, "locked"), 4096)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	recorded, err := securefs.ReadRegularFile(filepath.Join(filepath.Dir(lock.checkout), agentWorktreeOwnerFile), 4096)
	reason := strings.TrimSuffix(string(locked), "\n")
	if err != nil || !strings.HasPrefix(reason, agentWorktreeLockPrefix) || strings.TrimSuffix(string(recorded), "\n") != reason {
		return fmt.Errorf("saved subagent worktree has a manual or unverifiable Git lock")
	}
	// The OS lease is exclusive and was acquired before any managed Git lock
	// can be taken. A matching lock without a lease owner is stale.
	stale := *lock
	stale.reason = reason
	return stale.release(ctx)
}

func (w *isolatedWorkspace) HasWorktreeChanges(ctx context.Context) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, workspaceGitTimeout)
	defer cancel()
	head, err := gitexec.RunWorktreeGit(ctx, w.Root, "rev-parse", "--verify", "HEAD")
	if err != nil {
		return false, err
	}
	if head != w.BaseCommit {
		return true, nil
	}
	return gitexec.WorktreeDirty(ctx, w.Root)
}

func createWorkspaceTempDir(pattern string) (string, error) {
	tempDir, err := filepath.Abs(os.TempDir())
	if err != nil {
		return "", err
	}
	// Tool path validation rejects symlink components, including the
	// /var alias in the default macOS TMPDIR.
	tempDir, err = filepath.EvalSymlinks(tempDir)
	if err != nil {
		return "", err
	}
	return os.MkdirTemp(tempDir, pattern)
}

func prepareCopiedWorkspace(baseWorkDir string) (*isolatedWorkspace, error) {
	isolatedDir, err := createWorkspaceTempDir("gokin-agent-workspace-*")
	if err != nil {
		return nil, err
	}

	if err := copyWorkspaceTree(baseWorkDir, isolatedDir); err != nil {
		_ = os.RemoveAll(isolatedDir)
		return nil, err
	}

	return &isolatedWorkspace{
		Root:     isolatedDir,
		BaseRoot: baseWorkDir,
		Strategy: "copy",
		cleanup: func() error {
			return os.RemoveAll(isolatedDir)
		},
	}, nil
}

func applyGitWorkspaceChangesForPaths(baseWorkDir, isolatedWorkDir, baseCommit string, paths []string) (*isolatedWorkspaceApplyBackResult, error) {
	baseRepo, err := git.CheckGitRepo(context.Background(), baseWorkDir)
	if err != nil {
		return nil, err
	}
	if !baseRepo {
		return nil, fmt.Errorf("base workspace is not a git repository")
	}
	isolatedRepo, err := git.CheckGitRepo(context.Background(), isolatedWorkDir)
	if err != nil {
		return nil, err
	}
	if !isolatedRepo {
		return nil, fmt.Errorf("isolated workspace is not a git repository")
	}
	if err := refuseSubmoduleChanges(isolatedWorkDir); err != nil {
		return nil, err
	}

	if _, err := runGitCommand(isolatedWorkDir, "add", "-N", "--all"); err != nil {
		return nil, fmt.Errorf("failed to stage isolated workspace paths: %w", err)
	}

	nameArgs := []string{"diff", "--name-only", "-z", "--no-ext-diff", "--no-renames", baseCommit, "--"}
	nameArgs = append(nameArgs, paths...)
	changedFilesOut, err := runGitCommand(isolatedWorkDir, nameArgs...)
	if err != nil {
		return nil, fmt.Errorf("failed to list isolated workspace changes: %w", err)
	}
	changedFiles := parseGitPathList(changedFilesOut)
	if len(changedFiles) == 0 {
		return &isolatedWorkspaceApplyBackResult{}, nil
	}

	patchArgs := []string{"diff", "--binary", "--full-index", "--no-ext-diff", "--no-renames", baseCommit, "--"}
	patchArgs = append(patchArgs, paths...)
	patch, err := runGitCommand(isolatedWorkDir, patchArgs...)
	if err != nil {
		return nil, fmt.Errorf("failed to build isolated workspace patch: %w", err)
	}
	if len(patch) == 0 {
		return &isolatedWorkspaceApplyBackResult{ChangedFiles: changedFiles}, nil
	}

	workspaceApplyMu.Lock()
	defer workspaceApplyMu.Unlock()
	applyMode, err := selectGitApplyMode(baseWorkDir, patch)
	if err != nil {
		return nil, err
	}
	if err := gitApplyPatch(baseWorkDir, patch, applyMode, false); err != nil {
		return nil, fmt.Errorf("failed to apply isolated workspace patch: %w", err)
	}

	return &isolatedWorkspaceApplyBackResult{
		Mode:         applyMode,
		ChangedFiles: changedFiles,
		PatchBytes:   len(patch),
	}, nil
}

// refuseSubmoduleChanges fails when an isolated workspace has edits inside a
// submodule. A patch of the outer repository cannot carry them, and success
// would remove the only copy.
func refuseSubmoduleChanges(isolatedWorkDir string) error {
	ctx, cancel := context.WithTimeout(context.Background(), workspaceGitTimeout)
	defer cancel()
	dirty, err := gitexec.DirtySubmodules(ctx, isolatedWorkDir)
	if err != nil {
		return fmt.Errorf("failed to inspect submodules of the isolated workspace: %w", err)
	}
	if len(dirty) > 0 {
		return fmt.Errorf("changes inside submodules cannot be applied back: %s; they remain in %s", strings.Join(dirty, ", "), isolatedWorkDir)
	}
	return nil
}

func normalizeWorkspaceApplyPaths(files []string) ([]string, error) {
	seen := make(map[string]struct{}, len(files))
	paths := make([]string, 0, len(files))
	for _, raw := range files {
		// File names may legally begin or end with spaces. Preserve the exact
		// reviewed path; Clean is only for traversal/absolute-path validation.
		path := filepath.ToSlash(filepath.Clean(raw))
		if path == "" || path == "." || filepath.IsAbs(path) || path == ".." || strings.HasPrefix(path, "../") {
			return nil, fmt.Errorf("invalid reviewed workspace path %q", raw)
		}
		if _, ok := seen[path]; ok {
			continue
		}
		seen[path] = struct{}{}
		paths = append(paths, path)
	}
	return paths, nil
}

func collectGitWorkspaceChangePreviews(isolatedWorkDir, baseCommit string) ([]WorkspaceChangePreview, error) {
	if err := refuseSubmoduleChanges(isolatedWorkDir); err != nil {
		return nil, err
	}
	if _, err := runGitCommand(isolatedWorkDir, "add", "-N", "--all"); err != nil {
		return nil, fmt.Errorf("failed to stage isolated workspace paths for review: %w", err)
	}

	changedFilesOut, err := runGitCommand(isolatedWorkDir, "diff", "--name-status", "-z", "--no-ext-diff", "--no-renames", baseCommit, "--")
	if err != nil {
		return nil, fmt.Errorf("failed to list isolated workspace changes: %w", err)
	}
	changedFiles := parseGitPathList(changedFilesOut)
	if len(changedFiles) == 0 {
		return nil, nil
	}

	if len(changedFiles)%2 != 0 {
		return nil, fmt.Errorf("git returned incomplete workspace change records")
	}
	root, err := os.OpenRoot(isolatedWorkDir)
	if err != nil {
		return nil, err
	}
	defer root.Close()

	previews := make([]WorkspaceChangePreview, 0, len(changedFiles)/2)
	for i := 0; i < len(changedFiles); i += 2 {
		status, relPath := changedFiles[i], changedFiles[i+1]

		object := baseCommit + ":" + relPath
		var oldContent string
		entries, err := runGitCommand(isolatedWorkDir, "ls-tree", "--name-only", "-z", baseCommit, "--", ":(literal)"+relPath)
		if err != nil {
			return nil, fmt.Errorf("failed to locate baseline file %s: %w", relPath, err)
		}
		oldExists := len(entries) != 0
		if oldExists {
			oldBytes, err := runGitCommand(isolatedWorkDir, "cat-file", "blob", object)
			if err != nil {
				return nil, fmt.Errorf("failed to read baseline file %s: %w", relPath, err)
			}
			oldContent = workspacePreviewText(oldBytes)
		}
		var newContent string
		var newExists bool
		if status != "D" {
			newContent, newExists, err = readWorkspacePreviewFile(root, filepath.FromSlash(relPath))
			if err != nil {
				return nil, fmt.Errorf("failed to read isolated file %s: %w", relPath, err)
			}
		}
		if !oldExists && !newExists {
			continue
		}

		previews = append(previews, WorkspaceChangePreview{
			FilePath:   relPath,
			OldContent: oldContent,
			NewContent: newContent,
			IsNewFile:  !oldExists && newExists,
		})
	}

	return previews, nil
}

func selectGitApplyMode(baseWorkDir string, patch []byte) (string, error) {
	if err := gitApplyPatch(baseWorkDir, patch, "3way", true); err == nil {
		return "3way", nil
	} else if directErr := gitApplyPatch(baseWorkDir, patch, "direct", true); directErr == nil {
		return "direct", nil
	} else {
		return "", fmt.Errorf("git apply check failed (3way: %v; direct: %v)", err, directErr)
	}
}

func gitApplyPatch(workDir string, patch []byte, mode string, check bool) error {
	args := []string{"apply", "--whitespace=nowarn"}
	if check {
		args = append(args, "--check")
	}
	switch mode {
	case "3way":
		args = append(args, "--3way")
	case "direct":
	default:
		return fmt.Errorf("unsupported git apply mode %q", mode)
	}

	if _, err := runGitCommandWithInput(workDir, "", patch, args...); err != nil {
		return err
	}
	if check && mode == "3way" {
		return checkWorkspaceIndexMerge(workDir, patch)
	}
	return nil
}

// Git's --3way --check can succeed even when the real apply would write
// conflicts. Try the merge on a copy of the index before touching the parent.
func checkWorkspaceIndexMerge(workDir string, patch []byte) error {
	ctx, cancel := context.WithTimeout(context.Background(), workspaceGitTimeout)
	defer cancel()
	index, err := gitexec.RunWorktreeGit(ctx, workDir, "rev-parse", "--path-format=absolute", "--git-path", "index")
	if err != nil {
		return err
	}
	indexFile, err := os.Open(index)
	if err != nil {
		return err
	}
	defer indexFile.Close()
	scratch, err := os.MkdirTemp("", "gokin-apply-index-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(scratch)
	temp, err := os.OpenFile(filepath.Join(scratch, "index"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(temp, indexFile)
	closeErr := temp.Close()
	if copyErr != nil {
		return copyErr
	}
	if closeErr != nil {
		return closeErr
	}
	_, err = runGitCommandWithInput(workDir, temp.Name(), patch, "apply", "--cached", "--3way", "--whitespace=nowarn")
	return err
}

func runGitCommand(workDir string, args ...string) ([]byte, error) {
	return runGitCommandWithInput(workDir, "", nil, args...)
}

func runGitCommandWithInput(workDir, index string, input []byte, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), workspaceGitTimeout)
	defer cancel()

	cmdArgs := append([]string{"-C", workDir}, args...)
	cmd := gitexec.CommandContext(ctx, cmdArgs...)
	tools.KillProcessGroupOnCancel(cmd)
	// An inherited GIT_WORK_TREE would make the isolated checkout look unchanged.
	cmd.Env = gitexec.WithoutRepositoryVariables(cmd.Environ())
	if index != "" {
		cmd.Env = append(cmd.Env, "GIT_INDEX_FILE="+index)
	}
	if err := gitexec.SecureUnattended(ctx, cmd); err != nil {
		return nil, err
	}
	if len(input) > 0 {
		cmd.Stdin = bytes.NewReader(input)
	}

	output, err := cmd.CombinedOutput()
	if ctx.Err() == context.DeadlineExceeded {
		return output, fmt.Errorf("git %s timed out after %s: %w", strings.Join(args, " "), workspaceGitTimeout, ctx.Err())
	}
	if ctx.Err() == context.Canceled {
		return output, fmt.Errorf("git %s cancelled: %w", strings.Join(args, " "), ctx.Err())
	}
	if err != nil {
		return output, formatGitCommandError(args, output, err)
	}
	return output, nil
}

func formatGitCommandError(args []string, output []byte, err error) error {
	trimmed := strings.TrimSpace(string(output))
	if trimmed == "" {
		return fmt.Errorf("git %s failed: %w", strings.Join(args, " "), err)
	}
	return fmt.Errorf("git %s failed: %s", strings.Join(args, " "), trimmed)
}

func parseGitPathList(output []byte) []string {
	if len(output) == 0 {
		return nil
	}
	return strings.Split(strings.TrimSuffix(string(output), "\x00"), "\x00")
}

func readWorkspacePreviewFile(root *os.Root, path string) (string, bool, error) {
	info, err := root.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return "", false, nil
		}
		return "", false, err
	}

	if info.Mode()&os.ModeSymlink != 0 {
		target, err := root.Readlink(path)
		return target, err == nil, err
	}
	data, err := root.ReadFile(path)
	return workspacePreviewText(data), err == nil, err
}

func workspacePreviewText(data []byte) string {
	if bytes.IndexByte(data, 0) >= 0 || !utf8.Valid(data) {
		return "[binary content omitted]\n"
	}
	return string(data)
}

func copyWorkspaceTree(srcRoot, dstRoot string) error {
	return filepath.WalkDir(srcRoot, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}

		relPath, err := filepath.Rel(srcRoot, path)
		if err != nil {
			return err
		}
		if relPath == "." {
			return nil
		}

		targetPath := filepath.Join(dstRoot, relPath)
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}

		switch mode := info.Mode(); {
		case mode.IsDir():
			return os.MkdirAll(targetPath, mode.Perm())
		case mode&os.ModeSymlink != 0:
			linkTarget, err := os.Readlink(path)
			if err != nil {
				return err
			}
			// Validate symlink target is within srcRoot to prevent escape from
			// isolated workspace. An external symlink (../../etc/passwd) would
			// let the agent read/write outside the sandbox.
			absTarget := linkTarget
			if !filepath.IsAbs(linkTarget) {
				absTarget = filepath.Join(filepath.Dir(path), linkTarget)
			}
			absTarget = filepath.Clean(absTarget)
			if !strings.HasPrefix(absTarget, srcRoot+string(filepath.Separator)) && absTarget != srcRoot {
				logging.Debug("skipping external symlink in workspace copy",
					"link", path, "target", linkTarget)
				return nil // skip — don't copy symlinks that escape the workspace
			}
			return os.Symlink(linkTarget, targetPath)
		case mode.IsRegular():
			return copyRegularFile(path, targetPath, mode.Perm())
		default:
			return nil
		}
	})
}

func copyRegularFile(srcPath, dstPath string, perm os.FileMode) error {
	srcFile, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer srcFile.Close()

	if err := os.MkdirAll(filepath.Dir(dstPath), 0755); err != nil {
		return err
	}

	dstFile, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
	if err != nil {
		return err
	}

	if _, err := io.Copy(dstFile, srcFile); err != nil {
		_ = dstFile.Close()
		return err
	}

	return dstFile.Close()
}
