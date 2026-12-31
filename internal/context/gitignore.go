package context

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"gokin/internal/fileutil"
)

// Git's own pointer, config and exclude files are far smaller than this.
const maxGitMetadataBytes = 1 << 20

// gokinGitignoreEntries are paths that should be git-ignored.
var gokinGitignoreEntries = []string{
	".gokin/.session-memory.md",
	".gokin/.working-memory.md",
	".gokin/project-memory.md",
	".gokin/task-output/",
	".gokin/checkpoints/",
	".gokin/learning.yaml",
	".gokin/execution_journal.jsonl",
	".gokin/recovery_snapshot.json",
	".gokin/agent-output/",
	".gokin/agents/checkpoints/",
	"GOKIN.local.md",
}

// EnsureGokinGitignore keeps gokin's runtime files out of `git status`.
//
// The entries go to the repository's local exclude file (.git/info/exclude),
// never to the tracked .gitignore: starting gokin — even a read-only headless
// run — must not leave a modification in the user's repository. Entries the
// user's .gitignore already lists are skipped. Safe to call repeatedly; a
// failure is silent because ignoring runtime files is a convenience.
func EnsureGokinGitignore(workDir string) {
	commonDir := gitCommonDir(workDir)
	if commonDir == "" {
		return
	}
	// A link here would send the write to a file outside the repository.
	infoDir := filepath.Join(commonDir, "info")
	if info, err := os.Lstat(infoDir); err == nil && !info.IsDir() {
		return
	}
	excludePath := filepath.Join(infoDir, "exclude")
	existing, err := fileutil.ReadRegularFile(excludePath, maxGitMetadataBytes)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return
	}

	tracked, _ := os.ReadFile(filepath.Join(workDir, ".gitignore"))
	trackedLines := ignoreLines(string(tracked))
	excludeLines := ignoreLines(string(existing))

	var toAdd []string
	for _, entry := range gokinGitignoreEntries {
		if !trackedLines[entry] && !excludeLines[entry] {
			toAdd = append(toAdd, entry)
		}
	}
	if len(toAdd) == 0 {
		return
	}

	if err := os.MkdirAll(infoDir, 0o755); err != nil {
		return
	}
	f, err := os.OpenFile(excludePath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()

	var b strings.Builder
	if len(existing) > 0 && !strings.HasSuffix(string(existing), "\n") {
		b.WriteString("\n")
	}
	if !strings.Contains(string(existing), "# Gokin") {
		b.WriteString("# Gokin working files\n")
	}
	for _, entry := range toAdd {
		b.WriteString(entry + "\n")
	}
	_, _ = f.WriteString(b.String())
}

// ignoreLines returns the set of trimmed, non-comment lines of an ignore file.
func ignoreLines(content string) map[string]bool {
	lines := map[string]bool{}
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		if line != "" && !strings.HasPrefix(line, "#") {
			lines[line] = true
		}
	}
	return lines
}

// gitCommonDir resolves the git directory that holds info/exclude for a
// repository rooted at workDir, without spawning git. It handles a plain .git
// directory and the `.git` file of a linked worktree or a submodule. That file
// comes with the checkout, so the directory it names is used only when its own
// metadata points back here. It returns "" for anything else.
func gitCommonDir(workDir string) string {
	workDir, err := filepath.EvalSymlinks(workDir)
	if err != nil {
		return ""
	}
	dotGit := filepath.Join(workDir, ".git")
	info, err := os.Lstat(dotGit)
	if err != nil {
		return ""
	}
	if info.IsDir() {
		return dotGit
	}
	pointer, ok := strings.CutPrefix(readGitMetadata(dotGit), "gitdir:")
	if !ok {
		return ""
	}
	gitDir := resolveGitPointer(workDir, pointer)
	if gitDir == "" {
		return ""
	}

	// Linked worktree: <common>/worktrees/<name>/gitdir names this .git file.
	if common := readGitMetadata(filepath.Join(gitDir, "commondir")); common != "" {
		commonDir := resolveGitPointer(gitDir, common)
		if commonDir == "" || filepath.Dir(gitDir) != filepath.Join(commonDir, "worktrees") ||
			resolveGitPointer(gitDir, readGitMetadata(filepath.Join(gitDir, "gitdir"))) != dotGit {
			return ""
		}
		return commonDir
	}

	// Submodule: core.worktree in its config names this directory.
	for _, line := range strings.Split(readGitMetadata(filepath.Join(gitDir, "config")), "\n") {
		key, value, _ := strings.Cut(line, "=")
		if strings.EqualFold(strings.TrimSpace(key), "worktree") && resolveGitPointer(gitDir, strings.Trim(value, " \t\"")) == workDir {
			return gitDir
		}
	}
	return ""
}

func readGitMetadata(path string) string {
	data, _ := fileutil.ReadRegularFile(path, maxGitMetadataBytes)
	return strings.TrimSpace(string(data))
}

// resolveGitPointer returns the existing path a git pointer names, or "".
func resolveGitPointer(base, pointer string) string {
	pointer = strings.TrimSpace(pointer)
	if pointer == "" {
		return ""
	}
	if !filepath.IsAbs(pointer) {
		pointer = filepath.Join(base, pointer)
	}
	resolved, err := filepath.EvalSymlinks(pointer)
	if err != nil {
		return ""
	}
	return resolved
}
