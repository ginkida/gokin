package gitexec

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"gokin/internal/securefs"
)

// CopyWorktreeIncludes copies the intersection of the source's ignored,
// untracked files and the repository's .worktreeinclude patterns.
func CopyWorktreeIncludes(ctx context.Context, source, checkout string, requireDestinationIgnored bool) error {
	root, err := securefs.OpenCanonicalRoot(source)
	if err != nil {
		return err
	}
	defer root.Close()
	info, err := root.Lstat(".worktreeinclude")
	if os.IsNotExist(err) || err == nil && !info.Mode().IsRegular() {
		return nil
	}
	if err != nil {
		return err
	}
	rules, err := securefs.OpenRegularAt(root, ".worktreeinclude")
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	defer rules.Close()
	const maxRules = 1 << 20
	patterns, err := io.ReadAll(io.LimitReader(rules, maxRules+1))
	if err != nil {
		return err
	}
	if len(patterns) > maxRules {
		return fmt.Errorf(".worktreeinclude exceeds %d bytes", maxRules)
	}
	if len(bytes.TrimSpace(patterns)) == 0 {
		return nil
	}

	matcher, err := os.MkdirTemp("", "gokin-worktree-include-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(matcher)
	rulePath := filepath.Join(matcher, ".gitignore")
	if _, err := RunWorktreeGit(ctx, matcher, "init", "--quiet", "--template="); err != nil {
		return err
	}
	if err := os.WriteFile(rulePath, patterns, 0600); err != nil {
		return err
	}
	list, err := RunWorktreeGit(ctx, source, "-c", "core.fsmonitor=false", "ls-files", "-z", "--others", "--ignored",
		"--exclude-from="+rulePath, "--", ":(exclude,top).claude/worktrees")
	if err != nil || list == "" {
		return err
	}
	dest, err := securefs.OpenCanonicalRoot(checkout)
	if err != nil {
		return err
	}
	defer dest.Close()
	var paths []string
	var queries strings.Builder
	dirs := make(map[string]struct{})
	for path := range strings.SplitSeq(strings.TrimSuffix(list, "\x00"), "\x00") {
		local := filepath.FromSlash(path)
		if !filepath.IsLocal(local) || local == "." || filepath.Clean(local) != local {
			continue
		}
		if !worktreeIncludePathAvailable(dest, local) {
			continue
		}
		paths = append(paths, path)
		queries.WriteString(path + "\x00")
		for dir := filepath.ToSlash(filepath.Dir(path)); dir != "."; dir = filepath.ToSlash(filepath.Dir(dir)) {
			if _, exists := dirs[dir]; exists {
				break
			}
			dirs[dir] = struct{}{}
			queries.WriteString(dir + "/\x00")
		}
	}
	if len(paths) == 0 {
		return nil
	}
	ignored, err := worktreeCheckIgnored(ctx, source, queries.String())
	if err != nil {
		return err
	}
	var destinationIgnored map[string]bool
	if requireDestinationIgnored {
		destinationIgnored, err = worktreeCheckIgnored(ctx, checkout, strings.Join(paths, "\x00")+"\x00")
		if err != nil {
			return err
		}
	}
	queries.Reset()
	for dir := range dirs {
		if ignored[dir+"/"] {
			queries.WriteString(dir + "/\x00")
		}
	}
	includedDirs, err := worktreeCheckIgnored(ctx, matcher, queries.String())
	if err != nil {
		return err
	}
	prefixes := worktreeIncludePrefixes(string(patterns))
	for _, path := range paths {
		if !ignored[path] || requireDestinationIgnored && !destinationIgnored[path] ||
			!worktreeIncludeTraversable(path, ignored, includedDirs, prefixes) {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := copyWorktreeIncludeFile(root, dest, filepath.FromSlash(path)); err != nil {
			return fmt.Errorf("copy .worktreeinclude entry %q: %w", path, err)
		}
	}
	return nil
}

func worktreeIncludePathAvailable(root *os.Root, path string) bool {
	parts := strings.Split(path, string(filepath.Separator))
	var prefix string
	for i, part := range parts {
		prefix = filepath.Join(prefix, part)
		entry, err := root.Lstat(prefix)
		if os.IsNotExist(err) {
			return true
		}
		if err != nil || !entry.IsDir() || i == len(parts)-1 {
			return false
		}
	}
	return false
}

func worktreeCheckIgnored(ctx context.Context, dir, paths string) (map[string]bool, error) {
	matched := make(map[string]bool)
	if paths == "" {
		return matched, nil
	}
	cmd := CommandContext(ctx, "-c", "core.fsmonitor=false", "check-ignore", "-z", "--stdin")
	cmd.Dir = dir
	cmd.Env = PlanEnvironment()
	cmd.Stdin = strings.NewReader(paths)
	ignored, err := worktreeGitOutput(cmd)
	var exit *exec.ExitError
	if err != nil && (!errors.As(err, &exit) || exit.ExitCode() != 1) {
		return nil, err
	}
	for path := range strings.SplitSeq(strings.TrimSuffix(ignored, "\x00"), "\x00") {
		matched[path] = true
	}
	return matched, nil
}

// A directory explicitly named before a file pattern can be traversed even
// when Git ignores the entire directory. A bare wildcard for a filename does
// not open an ignored ancestor.
func worktreeIncludePrefixes(patterns string) map[string]bool {
	prefixes := make(map[string]bool)
	for line := range strings.SplitSeq(patterns, "\n") {
		line = strings.TrimPrefix(strings.TrimSuffix(line, "\r"), "/")
		if line == "" || line[0] == '!' || line[0] == '#' {
			continue
		}
		line, unanchored := strings.CutPrefix(line, "**/")
		prefix := ""
		if unanchored {
			prefix = "**/"
		}
		for {
			component, rest, slash := strings.Cut(line, "/")
			if !slash || component == "" || strings.ContainsAny(component, "*?[\\") {
				break
			}
			prefix += component + "/"
			prefixes[strings.TrimSuffix(prefix, "/")] = true
			line = rest
		}
	}
	return prefixes
}

func worktreeIncludeTraversable(path string, ignored, included, prefixes map[string]bool) bool {
	parent := filepath.ToSlash(filepath.Dir(path))
	var barrier string
	for parent != "." {
		if ignored[parent+"/"] {
			barrier = parent
		}
		parent = filepath.ToSlash(filepath.Dir(parent))
	}
	if barrier == "" || included[barrier+"/"] || prefixes[barrier] {
		return true
	}
	for suffix := barrier; suffix != ""; {
		if prefixes["**/"+suffix] {
			return true
		}
		_, suffix, _ = strings.Cut(suffix, "/")
	}
	return false
}

func copyWorktreeIncludeFile(source, dest *os.Root, path string) error {
	// Never materialize anything other than a regular ignored file.
	info, err := source.Lstat(path)
	if os.IsNotExist(err) || err == nil && !info.Mode().IsRegular() {
		return nil
	}
	if err != nil {
		return err
	}
	input, err := securefs.OpenRootRegularRead(source.Name(), path)
	if err != nil {
		return err
	}
	defer input.Close()
	dir := dest
	if parent := filepath.Dir(path); parent != "." {
		for part := range strings.SplitSeq(parent, string(filepath.Separator)) {
			if err := dir.Mkdir(part, 0700); err != nil && !os.IsExist(err) {
				return err
			}
			before, err := dir.Lstat(part)
			if err != nil {
				return err
			}
			if !before.IsDir() {
				// The selected base already owns this path.
				return nil
			}
			next, err := dir.OpenRoot(part)
			if err != nil {
				return err
			}
			defer next.Close()
			if opened, err := next.Stat("."); err != nil || !os.SameFile(before, opened) {
				return fmt.Errorf("checkout directory changed while copying")
			}
			dir = next
		}
	}
	name := filepath.Base(path)
	output, err := dir.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600|info.Mode().Perm()&0100)
	if os.IsExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(output, input)
	if err := errors.Join(copyErr, output.Close()); err != nil {
		_ = dir.Remove(name)
		return err
	}
	return nil
}
