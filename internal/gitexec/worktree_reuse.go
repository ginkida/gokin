package gitexec

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"gokin/internal/fileutil"
	"gokin/internal/securefs"
)

const worktreeRefreshAction = "gokin worktree refresh"
const worktreeRefreshBaseFile = "gokin-worktree-base"

// RecordWorktreeRefreshBase records a verified remote base for a later update.
func RecordWorktreeRefreshBase(path, common, branch, commit string) error {
	admin, registered, err := LinkedWorktreeDirectories(path)
	if err != nil || registered != common {
		return fmt.Errorf("worktree registration changed")
	}
	root, err := securefs.OpenCanonicalRoot(admin)
	if err != nil {
		return err
	}
	defer root.Close()
	data := []byte("refs/heads/" + branch + "\n" + commit + "\n")
	return fileutil.AtomicWriteInRoot(root, worktreeRefreshBaseFile, data, 0600, func() error {
		currentAdmin, currentCommon, err := LinkedWorktreeDirectories(path)
		if err != nil || currentAdmin != admin || currentCommon != common {
			return fmt.Errorf("worktree registration changed while recording its base")
		}
		return nil
	})
}

// RefreshNamedWorktree advances a reusable checkout only when its existing
// state and its relationship to the remote default branch can be verified.
func RefreshNamedWorktree(ctx context.Context, path, common, branch string) error {
	admin, registered, err := LinkedWorktreeDirectories(path)
	if err != nil || registered != common || !worktreeIdle(admin) {
		return nil
	}
	options, ok := worktreeSafeOptions(ctx, path, admin, common, branch)
	if !ok {
		return nil
	}
	run := func(args ...string) (string, error) {
		cmd := CommandContext(ctx, append(append([]string(nil), options...), args...)...)
		cmd.Dir = path
		cmd.Env = append(PlanEnvironment(), "GIT_NO_REPLACE_OBJECTS=1", "GIT_REFLOG_ACTION="+worktreeRefreshAction)
		return worktreeGitOutput(cmd)
	}
	// A status that looks into submodules would run programs from their settings.
	clean := func() bool {
		status, err := run("status", "--porcelain=v1", "--untracked-files=all", "--ignore-submodules=dirty")
		if err != nil || status != "" {
			return false
		}
		dirty, err := DirtySubmodules(ctx, path)
		return err == nil && len(dirty) == 0
	}
	if actual, err := run("rev-parse", "--show-toplevel"); err != nil || !sameWorktreePath(actual, path) {
		return nil
	}
	ref := "refs/heads/" + branch
	current, err := run("symbolic-ref", "--quiet", "HEAD")
	if err != nil || current != ref {
		return nil
	}
	tip, err := run("rev-parse", "--verify", ref+"^{commit}")
	if err != nil {
		return nil
	}
	entries, err := run("ls-files", "-v", "-z")
	if err != nil {
		return nil
	}
	for entry := range strings.SplitSeq(entries, "\x00") {
		if entry != "" && entry[0] != 'H' {
			return nil
		}
	}
	if !clean() {
		return nil
	}
	main := filepath.Dir(common)
	base := FreshWorktreeBase(ctx, main, common)
	if base == "HEAD" || base == tip {
		return nil
	}
	_, ancestorErr := run("merge-base", "--is-ancestor", tip, base)
	var ancestorExit *exec.ExitError
	if ancestorErr != nil && (!errors.As(ancestorErr, &ancestorExit) || ancestorExit.ExitCode() != 1) {
		return nil
	}
	fastForward := ancestorErr == nil
	if fastForward {
		if !worktreeAtSeedCommit(run, ref, tip) && !worktreeBaseRecorded(admin, ref, tip) &&
			!worktreeUpstreamDeleted(ctx, run, main, common, ref) {
			return nil
		}
	} else if !worktreeBaseRecorded(admin, ref, tip) {
		// When origin has rewritten its history, only a known previous remote
		// base is eligible. A local-only or unverified creation tip stays put.
		return nil
	}
	// Recheck after the potentially slow remote operations. Git also checks
	// the index and working tree before touching changed paths.
	if head, err := run("symbolic-ref", "--quiet", "HEAD"); err != nil || head != ref {
		return nil
	}
	if head, err := run("rev-parse", "--verify", "HEAD"); err != nil || head != tip {
		return nil
	}
	if !clean() || !worktreeIdle(admin) {
		return nil
	}
	if fastForward {
		_, err = run("merge", "--ff-only", "--no-autostash", "--no-overwrite-ignore", "--no-verify",
			"--no-verify-signatures", "--no-gpg-sign", "--no-stat", "--quiet", "--", base)
	} else {
		// Checkout -B updates the branch only after a successful checkout.
		// Without --force, Git refuses to overwrite local working files.
		_, err = run("checkout", "--quiet", "--no-overwrite-ignore", "--no-recurse-submodules", "--no-track",
			"-B", branch, base)
	}
	if err == nil {
		_ = RecordWorktreeRefreshBase(path, common, branch, base)
		return nil
	}
	if err != nil && ctx.Err() == nil {
		// Git can refuse to overwrite an ignored local file even when status
		// is clean. Reopen the old checkout if the failed update left it intact.
		after, headErr := run("rev-parse", "--verify", "HEAD")
		if headErr == nil && after == tip && clean() {
			return nil
		}
	}
	return err
}

func worktreeBaseRecorded(admin, ref, tip string) bool {
	data, err := securefs.ReadRegularFile(filepath.Join(admin, worktreeRefreshBaseFile), 1024)
	return err == nil && string(data) == ref+"\n"+tip+"\n"
}

func worktreeIdle(admin string) bool {
	for _, name := range []string{"locked", "index.lock", "HEAD.lock", "MERGE_HEAD", "MERGE_AUTOSTASH",
		"CHERRY_PICK_HEAD", "REVERT_HEAD", "rebase-merge", "rebase-apply", "sequencer", "BISECT_START"} {
		if _, err := os.Lstat(filepath.Join(admin, name)); !os.IsNotExist(err) {
			return false
		}
	}
	return true
}

func worktreeAtSeedCommit(run func(...string) (string, error), ref, tip string) bool {
	log, err := run("reflog", "show", "--format=%H%x09%gs", ref)
	if err != nil {
		return false
	}
	for line := range strings.SplitSeq(log, "\n") {
		commit, message, ok := strings.Cut(line, "\t")
		if ok && commit == tip && (strings.HasPrefix(message, "branch: Created from ") ||
			message == worktreeRefreshAction+": Fast-forward") {
			return true
		}
	}
	return false
}

func worktreeUpstreamDeleted(ctx context.Context, run func(...string) (string, error), main, common, ref string) bool {
	info, err := run("for-each-ref", "--format=%(upstream:remotename)%09%(upstream:remoteref)", "--", ref)
	remote, upstream, ok := strings.Cut(info, "\t")
	if err != nil || !ok || remote == "" || remote == "." || strings.ContainsAny(remote, "\r\n\x00") ||
		!strings.HasPrefix(upstream, "refs/heads/") {
		return false
	}
	if _, err := run("check-ref-format", upstream); err != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, worktreeFetchLimit)
	defer cancel()
	url, err := worktreeRemoteURL(ctx, main, remote)
	if err != nil {
		return false
	}
	transport, err := OpenWorktreeOrigin(ctx, main, common)
	if err != nil {
		return false
	}
	defer transport.Close()
	_, err = transport.Run("ls-remote", "--exit-code", "--refs", "--", url, upstream)
	var exit *exec.ExitError
	return errors.As(err, &exit) && exit.ExitCode() == 2
}

func worktreeSafeOptions(ctx context.Context, path, admin, common, branch string) ([]string, bool) {
	options := []string{"-c", "core.hooksPath=" + os.DevNull, "-c", "core.fsmonitor=false",
		"-c", "submodule.recurse=false", "-c", "maintenance.auto=false", "-c", "gc.auto=0",
		"-c", "rerere.enabled=false", "-c", "merge.autoStash=false"}
	drivers := make(map[string]bool)
	for _, file := range []string{filepath.Join(common, "config"), filepath.Join(admin, "config.worktree")} {
		info, err := os.Lstat(file)
		if os.IsNotExist(err) && filepath.Base(file) == "config.worktree" {
			continue
		}
		if err != nil || !info.Mode().IsRegular() {
			return nil, false
		}
		keys, err := RunWorktreeGit(ctx, path, "config", "--file", file, "--no-includes", "--name-only", "-z", "--list")
		if err != nil {
			return nil, false
		}
		for key := range strings.SplitSeq(keys, "\x00") {
			lower := strings.ToLower(key)
			if strings.HasPrefix(lower, "include.") || strings.HasPrefix(lower, "includeif.") ||
				strings.HasPrefix(lower, "extensions.partialclone") || strings.HasSuffix(lower, ".promisor") ||
				lower == "branch."+strings.ToLower(branch)+".mergeoptions" {
				return nil, false
			}
			if hook, ok := strings.CutPrefix(key, "hook."); ok && strings.Contains(hook, ".") { // hook.jobs names no hook
				end := strings.LastIndexByte(hook, '.')
				if end < 1 || strings.ContainsAny(hook[:end], "=\r\n") {
					return nil, false
				}
				options = append(options, "-c", "hook."+hook[:end]+".enabled=false")
			}
			if filter, ok := strings.CutPrefix(key, "filter."); ok {
				end := strings.LastIndexByte(filter, '.')
				if end < 1 || strings.ContainsAny(filter[:end], "=\r\n") {
					return nil, false
				}
				drivers[filter[:end]] = true
			}
		}
	}
	for driver := range drivers {
		for _, key := range []string{"clean=", "smudge=", "process=", "required=false"} {
			options = append(options, "-c", fmt.Sprintf("filter.%s.%s", driver, key))
		}
	}
	return options, true
}
