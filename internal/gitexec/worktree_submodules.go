package gitexec

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"gokin/internal/securefs"
)

// A linked checkout owns its submodule object stores. Removing its Git
// administrative directory can erase local objects even after deinit.
type inspectedSubmodule struct {
	path, gitDir, head, ref string
}

type worktreeSubmoduleInspection struct {
	modules        []inspectedSubmodule
	files, ignored int
	headChanged    bool
}

func (inspection *worktreeSubmoduleInspection) inspect(ctx context.Context, checkout RegisteredWorktree, entries string) (bool, string) {
	moduleStorage := filepath.Join(checkout.AdminDir, "modules")
	info, err := os.Lstat(moduleStorage)
	if !errors.Is(err, os.ErrNotExist) && (err != nil || !info.IsDir()) {
		return false, "Could not verify the worktree's submodule Git data directory."
	}
	for entry := range strings.SplitSeq(entries, "\x00") {
		if !strings.HasPrefix(entry, "H 160000 ") {
			continue
		}
		meta, path, ok := strings.Cut(entry, "\t")
		fields := strings.Fields(meta)
		local := filepath.FromSlash(path)
		if !ok || len(fields) != 4 || fields[3] != "0" || !validCommitID(fields[2]) || !filepath.IsLocal(local) || local == "." || filepath.Clean(local) != local {
			return false, "Could not verify a submodule index entry."
		}
		if issue := inspection.inspectModule(ctx, checkout.Path, local, fields[2], moduleStorage); issue != "" {
			return false, issue
		}
	}
	return info != nil, ""
}

func (inspection *worktreeSubmoduleInspection) inspectModule(ctx context.Context, checkoutPath, local, expected, moduleStorage string) string {
	unknown := fmt.Sprintf("Could not verify submodule %q.", local)
	root, err := securefs.OpenCanonicalRoot(checkoutPath)
	if err != nil {
		return unknown
	}
	defer root.Close()
	var relative string
	for component := range strings.SplitSeq(local, string(filepath.Separator)) {
		relative = filepath.Join(relative, component)
		info, err := root.Lstat(relative)
		if errors.Is(err, os.ErrNotExist) {
			return ""
		}
		if err != nil || !info.IsDir() {
			return unknown
		}
	}
	modulePath := filepath.Join(checkoutPath, local)
	dir, err := securefs.OpenCanonicalRoot(modulePath)
	if err != nil {
		return unknown
	}
	defer dir.Close()
	listing, err := dir.Open(".")
	if err != nil {
		return unknown
	}
	defer listing.Close()
	if _, err := listing.ReadDir(1); errors.Is(err, io.EOF) {
		return ""
	} else if err != nil {
		return unknown
	}
	pointer, err := readWorktreePointer(modulePath, ".git")
	if err != nil {
		return unknown
	}
	gitDir, ok := strings.CutPrefix(pointer, "gitdir: ")
	if !ok || gitDir == "" {
		return unknown
	}
	gitDir = worktreePointerPath(modulePath, gitDir)
	rel, err := filepath.Rel(moduleStorage, gitDir)
	if err != nil || rel == "." || !filepath.IsLocal(rel) {
		return unknown
	}
	metadata, err := securefs.OpenCanonicalRoot(gitDir)
	if err != nil {
		return unknown
	}
	defer metadata.Close()
	if _, err := metadata.Lstat("commondir"); !errors.Is(err, os.ErrNotExist) {
		return unknown
	}
	run, err := worktreeRemovalCommand(ctx, modulePath, gitDir, gitDir, "")
	if err != nil || !worktreeIdle(gitDir) {
		return unknown
	}
	actual, ref, err := worktreeHead(run)
	if err != nil {
		return unknown
	}
	entries, err := run("ls-files", "--stage", "-v", "-z")
	if err != nil {
		return unknown
	}
	for entry := range strings.SplitSeq(entries, "\x00") {
		if entry != "" && !strings.HasPrefix(entry, "H ") {
			return fmt.Sprintf("Could not verify the index or nested submodules of %q.", local)
		}
	}
	if _, issue := inspection.inspect(ctx, RegisteredWorktree{Path: modulePath, AdminDir: gitDir}, entries); issue != "" {
		return fmt.Sprintf("Within submodule %q. %s", local, issue)
	}
	status, err := run("status", "--porcelain=v1", "-z", "--ignored", "--untracked-files=all", "--ignore-submodules=dirty")
	if err != nil {
		return unknown
	}
	files, ignored, ok := worktreeStatusCounts(status)
	if !ok {
		return unknown
	}
	inspection.files += files
	inspection.ignored += ignored
	inspection.headChanged = inspection.headChanged || actual != expected
	inspection.modules = append(inspection.modules, inspectedSubmodule{path: modulePath, gitDir: gitDir, head: actual, ref: ref})
	return ""
}
