package gitexec

import (
	"context"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

// WorktreeRemoval describes the local state that a clean-only removal checked.
type WorktreeRemoval struct {
	Verified              bool
	Removed               bool
	BranchRemoved         bool
	Files                 int
	IgnoredFiles          int
	ExtraCommits          int
	HeadChanged           bool
	BranchChanged         bool
	IndexUnsafe           bool
	SubmoduleIssue        string
	SubmoduleArchive      string
	SubmoduleFiles        int
	SubmoduleIgnoredFiles int
	SubmoduleHeadChanged  bool
	archiveSubmodules     bool
}

// CreatedWorktree identifies a checkout and branch created by the session.
// Existing and hook-provided checkouts never receive this authority.
type CreatedWorktree struct {
	checkout     RegisteredWorktree
	rootInfo     os.FileInfo
	adminInfo    os.FileInfo
	commonInfo   os.FileInfo
	base, branch string
	reflog       string
	gitPath      string
}

// WorktreeCreation records the creation baseline separately from live handles.
type WorktreeCreation struct {
	Base   string `json:"base"`
	Branch string `json:"branch"`
	Reflog string `json:"reflog"`
}

func (owned CreatedWorktree) Creation() WorktreeCreation {
	return WorktreeCreation{Base: owned.base, Branch: owned.branch, Reflog: owned.reflog}
}

func IdentifyCreatedWorktree(ctx context.Context, checkout, common, base, branch string) (CreatedWorktree, error) {
	registered, err := RegisteredWorktreeAt(checkout)
	if err != nil || registered.CommonDir != common {
		return CreatedWorktree{}, fmt.Errorf("could not verify the new worktree registration")
	}
	head, err := RunWorktreeGit(ctx, checkout, "rev-parse", "--verify", "HEAD")
	if err != nil || head != base {
		return CreatedWorktree{}, fmt.Errorf("the worktree no longer points to its starting commit")
	}
	ref, err := RunWorktreeGit(ctx, checkout, "symbolic-ref", "HEAD")
	if err != nil || ref != "refs/heads/"+branch {
		return CreatedWorktree{}, fmt.Errorf("the worktree no longer points to its creation branch")
	}
	reflog, err := worktreeBranchReflog(ctx, checkout, branch)
	if err != nil {
		return CreatedWorktree{}, err
	}
	return captureCreatedWorktree(ctx, registered, WorktreeCreation{Base: base, Branch: branch, Reflog: reflog})
}

// RestoreCreatedWorktree refreshes the live directory handles for an
// authenticated creation record. Keep the original baseline even if HEAD has
// advanced. The owner must verify the saved checkout identity and hold its lease.
func RestoreCreatedWorktree(ctx context.Context, checkout RegisteredWorktree, creation WorktreeCreation) (CreatedWorktree, error) {
	current, err := RegisteredWorktreeAt(checkout.Path)
	if err != nil || current != checkout {
		return CreatedWorktree{}, fmt.Errorf("could not verify the restored worktree registration")
	}
	return captureCreatedWorktree(ctx, checkout, creation)
}

func captureCreatedWorktree(ctx context.Context, checkout RegisteredWorktree, creation WorktreeCreation) (CreatedWorktree, error) {
	if !validCommitID(creation.Base) || creation.Branch == "" {
		return CreatedWorktree{}, fmt.Errorf("invalid worktree creation base or branch")
	}
	if _, err := RunWorktreeGit(ctx, checkout.Path, "check-ref-format", "refs/heads/"+creation.Branch); err != nil {
		return CreatedWorktree{}, err
	}
	owned, err := captureWorktreeDirectories(ctx, checkout)
	if err != nil {
		return CreatedWorktree{}, err
	}
	owned.base, owned.branch, owned.reflog = creation.Base, creation.Branch, creation.Reflog
	return owned, nil
}

func captureWorktreeDirectories(ctx context.Context, checkout RegisteredWorktree) (CreatedWorktree, error) {
	root, rootErr := os.Lstat(checkout.Path)
	admin, adminErr := os.Lstat(checkout.AdminDir)
	repository, repoErr := os.Lstat(checkout.CommonDir)
	if rootErr != nil || adminErr != nil || repoErr != nil || !root.IsDir() || !admin.IsDir() || !repository.IsDir() {
		return CreatedWorktree{}, fmt.Errorf("could not identify worktree directories")
	}
	gitPath, _ := ctx.Value(executableKey{}).(string)
	return CreatedWorktree{
		checkout: checkout, rootInfo: root, adminInfo: admin, commonInfo: repository,
		gitPath: gitPath,
	}, nil
}

func worktreeBranchReflog(ctx context.Context, checkout, branch string) (string, error) {
	return RunWorktreeGit(ctx, checkout, "reflog", "show", "-n", "2", "--format=%H %gs", "refs/heads/"+branch, "--")
}

func (owned CreatedWorktree) Owns(checkout RegisteredWorktree) bool {
	if owned.rootInfo == nil || owned.checkout != checkout {
		return false
	}
	root, err := os.Lstat(checkout.Path)
	if err != nil || !root.IsDir() || !os.SameFile(owned.rootInfo, root) {
		return false
	}
	admin, err := os.Lstat(checkout.AdminDir)
	if err != nil || !admin.IsDir() || !os.SameFile(owned.adminInfo, admin) {
		return false
	}
	return owned.repositoryCurrent()
}

func (owned CreatedWorktree) repositoryCurrent() bool {
	info, err := os.Lstat(owned.checkout.CommonDir)
	return err == nil && info.IsDir() && os.SameFile(owned.commonInfo, info)
}

// InspectRemoval checks the checkout against the original creation state.
func (owned CreatedWorktree) InspectRemoval(ctx context.Context) (WorktreeRemoval, error) {
	checkout := owned.checkout
	if !owned.Owns(checkout) || !worktreeIdle(checkout.AdminDir) {
		return WorktreeRemoval{}, fmt.Errorf("worktree ownership or idle state could not be verified")
	}
	run, err := worktreeRemovalCommand(ctxWithWorktreeGit(ctx, owned.gitPath), checkout.Path, checkout.AdminDir, checkout.CommonDir, owned.branch)
	if err != nil {
		return WorktreeRemoval{}, err
	}
	return inspectWorktreeRemoval(ctxWithWorktreeGit(ctx, owned.gitPath), run, checkout, owned.base, owned.branch), nil
}

// Remove removes an unchanged checkout and its unadvanced creation branch.
// A failure to delete the ref is reported alongside successful removal.
func (owned CreatedWorktree) Remove(ctx context.Context) (WorktreeRemoval, error) {
	if owned.gitPath != "" {
		ctx = WithExecutable(ctx, owned.gitPath)
	}
	checkout := owned.checkout
	if !owned.Owns(checkout) {
		return WorktreeRemoval{}, fmt.Errorf("worktree ownership could not be verified")
	}
	result, err := removeUnchangedWorktree(ctx, checkout.Path, checkout.CommonDir, owned.base, owned.branch, func() error {
		if !owned.Owns(checkout) {
			return fmt.Errorf("worktree ownership changed before removal")
		}
		reflog, err := worktreeBranchReflog(ctx, checkout.Path, owned.branch)
		if err != nil || reflog != owned.reflog {
			return fmt.Errorf("the creation branch reflog changed. Use action keep to preserve it")
		}
		return nil
	})
	if !result.Removed || err != nil {
		return result, err
	}
	return owned.removeBranch(ctx, owned.base, result)
}

func (owned CreatedWorktree) removeBranch(ctx context.Context, tip string, result WorktreeRemoval) (WorktreeRemoval, error) {
	if !owned.repositoryCurrent() {
		return result, fmt.Errorf("the repository changed before branch removal")
	}
	checkout := owned.checkout
	ref := "refs/heads/" + owned.branch
	run := func(args ...string) (string, error) {
		options := []string{"-c", "core.hooksPath=" + os.DevNull, "--git-dir=" + checkout.CommonDir}
		return RunWorktreeGit(ctx, filepath.Dir(checkout.CommonDir), append(options, args...)...)
	}
	owners, err := run("for-each-ref", "--format=%(worktreepath)", "--", ref)
	if err != nil || owners != "" {
		return result, fmt.Errorf("could not confirm branch %s is unused", owned.branch)
	}
	if _, err := run("update-ref", "--no-deref", "-d", ref, tip); err != nil {
		return result, fmt.Errorf("branch %s was kept: %w", owned.branch, err)
	}
	result.BranchRemoved = true
	return result, nil
}

// RemoveUnchangedWorktree removes a checkout only at its recorded starting
// commit and branch. An empty branch requires detached HEAD.
func RemoveUnchangedWorktree(ctx context.Context, checkout, common, base, branch string) (WorktreeRemoval, error) {
	return removeUnchangedWorktree(ctx, checkout, common, base, branch, nil)
}

func removeUnchangedWorktree(ctx context.Context, checkout, common, base, branch string, beforeRemove func() error) (WorktreeRemoval, error) {
	var result WorktreeRemoval
	admin, registered, err := LinkedWorktreeDirectories(checkout)
	if err != nil || registered != common || !worktreeIdle(admin) {
		return result, nil
	}
	run, err := worktreeRemovalCommand(ctx, checkout, admin, common, branch)
	if err != nil {
		return result, nil
	}
	result = inspectWorktreeRemoval(ctx, run, RegisteredWorktree{Path: checkout, AdminDir: admin, CommonDir: common}, base, branch)
	if !result.Clean() || result.IndexUnsafe {
		return result, nil
	}
	if result.archiveSubmodules && beforeRemove == nil {
		// Automatic sweeps lack a session owner to report the retained data to.
		result.SubmoduleIssue = "The worktree contains submodule Git data."
		return result, nil
	}
	if beforeRemove != nil {
		if err := beforeRemove(); err != nil {
			return result, err
		}
		if !worktreeIdle(admin) {
			return result, fmt.Errorf("worktree became busy before removal")
		}
	}
	registeredCheckout := RegisteredWorktree{Path: checkout, AdminDir: admin, CommonDir: common}
	result.SubmoduleArchive, err = removeInspectedCheckout(ctx, run, registeredCheckout, false, result.archiveSubmodules)
	if err != nil {
		if beforeRemove != nil {
			_, statErr := os.Lstat(checkout)
			result.Removed = os.IsNotExist(statErr)
		}
		return result, fmt.Errorf("remove unchanged worktree: %w", err)
	}
	result.Removed = true
	return result, nil
}

func worktreeRemovalCommand(ctx context.Context, checkout, admin, common, branch string) (func(...string) (string, error), error) {
	options, ok := worktreeSafeOptions(ctx, checkout, admin, common, branch)
	if !ok {
		return nil, fmt.Errorf("worktree Git configuration could not be verified")
	}
	run := func(args ...string) (string, error) {
		dir := checkout
		command := append([]string(nil), options...)
		if len(args) >= 2 && args[0] == "worktree" && args[1] == "remove" {
			// A process with its working directory inside the checkout can
			// prevent Git from deleting that directory on Windows.
			dir = filepath.Dir(common)
			command = append(command, "--git-dir="+common)
		}
		cmd := CommandContext(ctx, append(command, args...)...)
		cmd.Dir = dir
		cmd.Env = append(PlanEnvironment(), "GIT_NO_REPLACE_OBJECTS=1")
		return worktreeGitOutput(cmd)
	}
	if root, err := run("rev-parse", "--show-toplevel"); err != nil || !sameWorktreePath(root, checkout) {
		return nil, fmt.Errorf("Git no longer recognizes the selected checkout root")
	}
	return run, nil
}

func sameWorktreePath(gitPath, expected string) bool {
	gitPath = filepath.Clean(gitPath)
	if gitPath == expected {
		return true
	}
	// Git for Windows may print a different casing for the same path.
	// Confirm the directory identity in case NTFS case sensitivity is enabled.
	if runtime.GOOS != "windows" || !strings.EqualFold(gitPath, expected) {
		return false
	}
	actual, actualErr := os.Stat(gitPath)
	wanted, wantedErr := os.Stat(expected)
	return actualErr == nil && wantedErr == nil && os.SameFile(actual, wanted)
}

func inspectWorktreeRemoval(ctx context.Context, run func(...string) (string, error), checkout RegisteredWorktree, base, branch string) WorktreeRemoval {
	var submodules worktreeSubmoduleInspection
	return inspectWorktreeRemovalWithModules(ctx, run, checkout, base, branch, &submodules)
}

func inspectWorktreeRemovalWithModules(ctx context.Context, run func(...string) (string, error), checkout RegisteredWorktree, base, branch string, submodules *worktreeSubmoduleInspection) WorktreeRemoval {
	var result WorktreeRemoval
	if !validCommitID(base) {
		return result
	}
	head, currentRef, err := worktreeHead(run)
	if err != nil {
		return result
	}
	result.HeadChanged = head != base
	if result.HeadChanged {
		count, err := run("rev-list", "--count", base+".."+head, "--")
		if err != nil {
			return result
		}
		result.ExtraCommits, err = strconv.Atoi(count)
		if err != nil || result.ExtraCommits < 0 {
			return result
		}
	}
	expectedRef := "HEAD"
	if branch != "" {
		expectedRef = "refs/heads/" + branch
	}
	result.BranchChanged = currentRef != expectedRef
	entries, err := run("ls-files", "--stage", "-v", "-z")
	if err != nil {
		return result
	}
	for entry := range strings.SplitSeq(entries, "\x00") {
		if entry != "" && !strings.HasPrefix(entry, "H ") {
			result.IndexUnsafe = true
			return result
		}
	}
	archive, issue := submodules.inspect(ctx, checkout, entries)
	if issue != "" {
		result.SubmoduleIssue = issue
		return result
	}
	status, err := run("status", "--porcelain=v1", "-z", "--ignored", "--untracked-files=all", "--ignore-submodules=dirty")
	if err != nil {
		return result
	}
	files, ignored, ok := worktreeStatusCounts(status)
	if !ok {
		return result
	}
	result.Files, result.IgnoredFiles = files, ignored
	result.SubmoduleFiles, result.SubmoduleIgnoredFiles = submodules.files, submodules.ignored
	result.SubmoduleHeadChanged = submodules.headChanged
	result.Verified = true
	result.archiveSubmodules = archive
	return result
}

func worktreeStatusCounts(status string) (files, ignored int, verified bool) {
	for status != "" {
		record, rest, found := strings.Cut(status, "\x00")
		if !found || len(record) < 4 || record[2] != ' ' {
			return 0, 0, false
		}
		status = rest
		if record[:2] == "!!" {
			ignored++
		} else {
			files++
		}
		if strings.ContainsAny(record[:2], "RC") {
			// Porcelain -z follows a rename or copy with its origin pathname.
			source, rest, found := strings.Cut(status, "\x00")
			if !found || source == "" {
				return 0, 0, false
			}
			status = rest
		}
	}
	return files, ignored, true
}

func validCommitID(value string) bool {
	if len(value) != 40 && len(value) != 64 {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}
