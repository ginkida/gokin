package gitexec

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"gokin/internal/securefs"
)

type discardFileReader struct {
	ctx  context.Context
	file io.Reader
}

func (reader discardFileReader) Read(buffer []byte) (int, error) {
	if err := reader.ctx.Err(); err != nil {
		return 0, err
	}
	return reader.file.Read(buffer)
}

// WorktreeDiscard captures the state an operator is asked to discard. Its
// private fields make the starting commit, index and file bytes part of the
// approval even when Git would display the same porcelain status.
type WorktreeDiscard struct {
	Summary        WorktreeRemoval
	RetainedBranch string

	checkout    RegisteredWorktree
	head        string
	ref         string
	creationTip string
	reflog      string
	digest      [sha256.Size]byte
}

func (owned CreatedWorktree) PreviewDiscard(ctx context.Context) (WorktreeDiscard, error) {
	run, err := owned.discardCommand(ctx)
	if err != nil {
		return WorktreeDiscard{}, err
	}
	return owned.captureDiscard(ctx, run)
}

func (owned CreatedWorktree) RemoveDiscarded(ctx context.Context, approved WorktreeDiscard, approvalCurrent func() bool) (WorktreeRemoval, error) {
	run, err := owned.discardCommand(ctx)
	if err != nil {
		return WorktreeRemoval{}, err
	}
	current, err := owned.captureDiscard(ctx, run)
	if err != nil {
		return WorktreeRemoval{}, err
	}
	if current != approved {
		return WorktreeRemoval{}, fmt.Errorf("worktree changed after discard approval. Review it and request approval again")
	}
	if err := ctx.Err(); err != nil {
		return WorktreeRemoval{}, err
	}
	if approvalCurrent == nil || !approvalCurrent() {
		return WorktreeRemoval{}, fmt.Errorf("worktree discard approval expired before removal")
	}
	result := current.Summary
	result.SubmoduleArchive, err = removeInspectedCheckout(ctx, run, owned.checkout, true, result.archiveSubmodules)
	if err != nil {
		_, statErr := os.Lstat(owned.checkout.Path)
		result.Removed = os.IsNotExist(statErr)
		return result, err
	}
	result.Removed = true
	ctx = ctxWithWorktreeGit(ctx, owned.gitPath)
	if !owned.repositoryCurrent() {
		return result, fmt.Errorf("the repository changed before branch removal")
	}
	reflog, err := worktreeBranchReflog(ctx, filepath.Dir(owned.checkout.CommonDir), owned.branch)
	if err != nil || reflog != current.reflog {
		return result, fmt.Errorf("branch %s was kept because its reflog changed", owned.branch)
	}
	return owned.removeBranch(ctx, current.creationTip, result)
}

func ctxWithWorktreeGit(ctx context.Context, path string) context.Context {
	if path != "" {
		return WithExecutable(ctx, path)
	}
	return ctx
}

func (owned CreatedWorktree) discardCommand(ctx context.Context) (func(...string) (string, error), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	checkout := owned.checkout
	current, err := RegisteredWorktreeAt(checkout.Path)
	if err != nil || !owned.Owns(current) || !worktreeIdle(checkout.AdminDir) {
		return nil, fmt.Errorf("worktree ownership or idle state could not be verified")
	}
	ctx = ctxWithWorktreeGit(ctx, owned.gitPath)
	return worktreeRemovalCommand(ctx, checkout.Path, checkout.AdminDir, checkout.CommonDir, owned.branch)
}

func (owned CreatedWorktree) captureDiscard(ctx context.Context, run func(...string) (string, error)) (WorktreeDiscard, error) {
	head, activeRef, err := worktreeHead(run)
	if err != nil {
		return WorktreeDiscard{}, err
	}
	var submodules worktreeSubmoduleInspection
	state := WorktreeDiscard{checkout: owned.checkout, Summary: inspectWorktreeRemovalWithModules(ctxWithWorktreeGit(ctx, owned.gitPath), run, owned.checkout, owned.base, owned.branch, &submodules)}
	if !state.Summary.Verified {
		if state.Summary.SubmoduleIssue != "" {
			return WorktreeDiscard{}, fmt.Errorf("%s", state.Summary.SubmoduleIssue)
		}
		return WorktreeDiscard{}, fmt.Errorf("could not verify the worktree index for discard")
	}
	ref := "refs/heads/" + owned.branch
	if state.Summary.BranchChanged != (activeRef != ref) {
		return WorktreeDiscard{}, fmt.Errorf("worktree branch changed while inspecting it")
	}
	creationTip, err := run("rev-parse", "--verify", ref)
	if err != nil || !validCommitID(creationTip) {
		return WorktreeDiscard{}, fmt.Errorf("could not verify the worktree branch tip")
	}
	state.head, state.ref, state.creationTip = head, activeRef, creationTip
	if state.Summary.BranchChanged {
		// An attached alternate branch retains its commits. Detached HEAD
		// has no branch ref to preserve, so include its additional commits.
		args := []string{"rev-list", "--count", creationTip}
		if branch, attached := strings.CutPrefix(activeRef, "refs/heads/"); attached {
			state.RetainedBranch = branch
			args = append(args, "--not", owned.base, head)
		} else {
			args = append(args, head, "--not", owned.base)
		}
		count, err := run(append(args, "--")...)
		additional, parseErr := strconv.Atoi(count)
		if err != nil || parseErr != nil || additional < 0 {
			return WorktreeDiscard{}, fmt.Errorf("could not count worktree commits for discard")
		}
		state.Summary.ExtraCommits = additional
	}
	state.reflog, err = run("reflog", "show", "-n", "2", "--format=%H %gs", ref, "--")
	if err != nil {
		return WorktreeDiscard{}, err
	}
	state.digest, err = fingerprintDiscardFiles(ctx, owned.checkout, submodules.modules)
	if err != nil {
		return WorktreeDiscard{}, err
	}
	current, err := RegisteredWorktreeAt(owned.checkout.Path)
	if err != nil || !owned.Owns(current) || !worktreeIdle(current.AdminDir) {
		return WorktreeDiscard{}, fmt.Errorf("checkout changed or became busy while inspecting it")
	}
	lastHead, lastRef, err := worktreeHead(run)
	if err != nil || lastHead != state.head || lastRef != state.ref {
		return WorktreeDiscard{}, fmt.Errorf("worktree branch changed while inspecting it")
	}
	if lastTip, err := run("rev-parse", "--verify", ref); err != nil || lastTip != creationTip {
		return WorktreeDiscard{}, fmt.Errorf("creation branch changed while inspecting it")
	}
	return state, nil
}

func fingerprintDiscardFiles(ctx context.Context, checkout RegisteredWorktree, submodules []inspectedSubmodule) ([sha256.Size]byte, error) {
	hash := sha256.New()
	// Reuse one buffer across the checkout. The caller's deadline bounds
	// inspection, including the time spent reading any individual file.
	buffer := make([]byte, 128<<10)
	addFile := func(dir, name string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		f, err := securefs.OpenRootRegularRead(dir, name)
		if err != nil {
			return err
		}
		defer f.Close()
		before, err := f.Stat()
		if err != nil {
			return err
		}
		fileHash := sha256.New()
		reader := discardFileReader{ctx: ctx, file: f}
		count, err := io.CopyBuffer(fileHash, io.LimitReader(reader, before.Size()), buffer)
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		after, statErr := f.Stat()
		if statErr != nil || count != before.Size() ||
			after.Size() != before.Size() || !after.ModTime().Equal(before.ModTime()) || after.Mode() != before.Mode() {
			return fmt.Errorf("file changed while inspecting worktree discard")
		}
		fmt.Fprintf(hash, "%x\n", fileHash.Sum(nil))
		return nil
	}
	if err := addFile(checkout.AdminDir, "index"); err != nil {
		return [sha256.Size]byte{}, err
	}
	markers := make(map[string]bool, len(submodules))
	for _, submodule := range submodules {
		markers[filepath.Join(submodule.path, ".git")] = true
		fmt.Fprintf(hash, "%q %q %q %q\n", submodule.path, submodule.gitDir, submodule.head, submodule.ref)
		if err := addFile(submodule.gitDir, "index"); err != nil {
			return [sha256.Size]byte{}, err
		}
	}
	err := filepath.WalkDir(checkout.Path, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, err := filepath.Rel(checkout.Path, path)
		if err != nil {
			return err
		}
		if entry.Name() == ".git" && rel != ".git" {
			if !markers[path] || !entry.Type().IsRegular() {
				return fmt.Errorf("unverified nested Git metadata prevents safe discard")
			}
			delete(markers, path)
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		fmt.Fprintf(hash, "%q %d\n", rel, info.Mode())
		switch {
		case info.IsDir():
			return nil
		case info.Mode().IsRegular():
			return addFile(checkout.Path, rel)
		case info.Mode()&os.ModeSymlink != 0:
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			fmt.Fprintf(hash, "%q\n", target)
			return nil
		default:
			return fmt.Errorf("special file prevents safe discard")
		}
	})
	var digest [sha256.Size]byte
	if err == nil && len(markers) != 0 {
		err = fmt.Errorf("submodule registration changed while inspecting the worktree")
	}
	copy(digest[:], hash.Sum(nil))
	return digest, err
}
