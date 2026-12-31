package tools

import (
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"gokin/internal/gitexec"
	"gokin/internal/permission"
	"gokin/internal/security"

	"google.golang.org/genai"
)

// GitDiffTool shows differences between commits, branches, or files.
type GitDiffTool struct {
	workDir       string
	pathValidator *security.PathValidator
}

// NewGitDiffTool creates a new GitDiffTool instance.
func NewGitDiffTool(workDir string) *GitDiffTool {
	return &GitDiffTool{
		workDir:       workDir,
		pathValidator: newWorkspacePathValidator(workDir, nil),
	}
}

func (t *GitDiffTool) Name() string {
	return "git_diff"
}

func (t *GitDiffTool) Description() string {
	return "Shows differences between commits, branches, or working tree. Can show full diff or just file names with status."
}

func (t *GitDiffTool) Declaration() *genai.FunctionDeclaration {
	return &genai.FunctionDeclaration{
		Name:        t.Name(),
		Description: t.Description(),
		Parameters: &genai.Schema{
			Type: genai.TypeObject,
			Properties: map[string]*genai.Schema{
				"from": {
					Type:        genai.TypeString,
					Description: "Starting commit/branch (default: HEAD). Use empty string for unstaged changes.",
				},
				"to": {
					Type:        genai.TypeString,
					Description: "Ending commit/branch. Omit to compare with working tree.",
				},
				"name_status": {
					Type:        genai.TypeBoolean,
					Description: "Only show file names and status (A=added, M=modified, D=deleted)",
				},
				"file": {
					Type:        genai.TypeString,
					Description: "Show diff for a specific file only",
				},
				"staged": {
					Type:        genai.TypeBoolean,
					Description: "Show staged changes (--cached). Ignored if from/to are specified.",
				},
			},
		},
	}
}

func (t *GitDiffTool) Validate(args map[string]any) error {
	// All parameters are optional
	return nil
}

func (t *GitDiffTool) Execute(ctx context.Context, args map[string]any) (ToolResult, error) {
	from := GetStringDefault(args, "from", "")
	to := GetStringDefault(args, "to", "")
	nameStatus := GetBoolDefault(args, "name_status", false)
	file := GetStringDefault(args, "file", "")
	staged := GetBoolDefault(args, "staged", false)
	if t.pathValidator == nil {
		return NewErrorResult("security error: path validator not initialized"), nil
	}

	// "<commit>:<path>" would diff one file's content under another file's name.
	if strings.Contains(from+to, ":") {
		return NewErrorResult("invalid git ref: name a commit or branch, and pass the path as file"), nil
	}

	// Commands below share the lookup of the repository's filters.
	ctx = gitexec.WithFilterCache(ctx)

	// Build git diff command
	var cmdArgs []string
	if nameStatus {
		cmdArgs = append(cmdArgs, "--name-status")
	}

	// Handle different diff modes
	if from != "" && to != "" {
		if !isValidGitRef(from) || !isValidGitRef(to) {
			return NewErrorResult("invalid git ref: must not start with '-'"), nil
		}
		// Diff between two refs
		cmdArgs = append(cmdArgs, from+".."+to)
	} else if from != "" {
		if !isValidGitRef(from) {
			return NewErrorResult("invalid git ref: must not start with '-'"), nil
		}
		// Diff from a ref to working tree
		cmdArgs = append(cmdArgs, from)
	} else if staged {
		// Staged changes
		cmdArgs = append(cmdArgs, "--cached")
	}
	// else: unstaged changes (no additional args needed)
	refs := []string{from, to}
	if first, second, ok := strings.Cut(from, ".."); ok && to == "" { // also "a...b"
		refs = []string{first, strings.TrimPrefix(second, ".")}
	}
	for _, ref := range refs {
		ref = strings.TrimSuffix(ref, "^!")
		if ref == "" {
			continue // Git reads a missing end of a range as HEAD
		}
		// A blob id would do the same as "<commit>:<path>" above.
		if err := t.gitCmd(ctx, "rev-parse", "--verify", "--quiet", "--end-of-options", ref+"^{tree}").Run(); err != nil {
			return NewErrorResult(fmt.Sprintf("invalid git ref %q: name an existing commit, branch or tag", ref)), nil
		}
	}

	scope, requested := ".", ""
	if file != "" {
		var err error
		scope, requested, err = validateGitPath(t.workDir, file, t.pathValidator)
		if err != nil {
			return NewErrorResult(fmt.Sprintf("file path validation failed: %s", err)), nil
		}
	}

	var withheld, denied []string
	if !nameStatus {
		var err error
		if withheld, denied, err = t.withheldChanges(ctx, cmdArgs, scope, requested); err != nil {
			return NewErrorResult(fmt.Sprintf("git diff failed: %s", gitErrText(err))), nil
		}
	}
	// With no explicit, validated pathspec, --relative is the security boundary
	// for a workDir that is a subdirectory of a larger repository: it excludes
	// sibling/parent changes from the result.
	if file == "" {
		cmdArgs = append(cmdArgs, "--relative")
	}
	// "literal" keeps a path such as :(top)secret from being read as magic.
	cmdArgs = append(cmdArgs, "--", ":(literal)"+scope)
	for _, path := range slices.Concat(withheld, denied) {
		cmdArgs = append(cmdArgs, ":(top,exclude,literal)"+path)
	}

	output, err := t.gitCmd(ctx, append([]string{"diff"}, cmdArgs...)...).Output()
	if err != nil {
		return NewErrorResult(fmt.Sprintf("git diff failed: %s", gitErrText(err))), nil
	}

	var notes []string
	if len(withheld) > 0 {
		notes = append(notes, fmt.Sprintf("Content withheld for %d changed credential-like file(s): %s. To see one, call git_diff with file=<path> (requires approval).",
			len(withheld), t.firstNames(ctx, withheld)))
	}
	if len(denied) > 0 {
		notes = append(notes, fmt.Sprintf("Content withheld for %d changed file(s) that a Read rule denies: %s.", len(denied), t.firstNames(ctx, denied)))
	}
	note := strings.Join(notes, "\n")
	if !staged && to == "" && !strings.Contains(from, "..") {
		if submodules := gitexec.SubmoduleNote(ctx, t.workDir, scope); submodules != "" {
			note = strings.TrimSpace(note + "\n" + submodules)
		}
	}
	result := strings.TrimSpace(string(output))
	if result == "" {
		if note != "" {
			return NewSuccessResult("No other differences found.\n\n" + note), nil
		}
		return NewSuccessResult("No differences found."), nil
	}

	// Truncate if output is too large (rune-safe)
	const maxLen = 50000
	if runes := []rune(result); len(runes) > maxLen {
		result = string(runes[:maxLen]) + "\n\n... (diff truncated — use specific file paths to narrow the diff)"
	}

	// Build actionable summary for --name-status mode
	if nameStatus {
		var builder strings.Builder
		builder.WriteString(actionableGitDiffSummary(result))
		builder.WriteString("\n")
		builder.WriteString(result)
		if note != "" {
			builder.WriteString("\n\n" + note)
		}
		return NewSuccessResult(builder.String()), nil
	}

	if note != "" {
		result += "\n\n" + note
	}
	return NewSuccessResult(result), nil
}

func (t *GitDiffTool) gitCmd(ctx context.Context, args ...string) *exec.Cmd {
	cmd := newProcessGroupCommand(ctx, "git", args...)
	cmd.Dir = t.workDir
	if err := gitexec.SecureUnattended(ctx, cmd); err != nil {
		cmd.Err = err // surfaces from Output, so nothing runs
	}
	return cmd
}

// firstNames spells names from the repository root the way the file argument
// takes them: relative to the workspace.
func (t *GitDiffTool) firstNames(ctx context.Context, names []string) string {
	more := ""
	if len(names) > 10 {
		names, more = names[:10], ", ..."
	}
	prefix, _ := t.gitCmd(ctx, "rev-parse", "--show-prefix").Output()
	shown := make([]string, 0, len(names))
	for _, name := range names {
		shown = append(shown, strings.TrimPrefix(name, strings.TrimSpace(string(prefix))))
	}
	return strings.Join(shown, ", ") + more
}

// withheldChanges lists the changed files whose content this call must not
// return, named from the repository root: credential-like files, and files a
// Read rule denies. The permission layer approves only a file that the call
// names, so that one (requested) is left out; a directory approves nothing.
func (t *GitDiffTool) withheldChanges(ctx context.Context, diffArgs []string, scope, requested string) (credentials, denied []string, err error) {
	rootOut, err := t.gitCmd(ctx, "rev-parse", "--show-toplevel").Output()
	if err != nil {
		return nil, nil, err
	}
	root := filepath.FromSlash(strings.TrimRight(string(rootOut), "\r\n"))
	// --no-renames reports both names of a renamed file.
	args := append([]string{"-c", "diff.relative=false", "diff"}, diffArgs...)
	args = append(args, "--name-only", "--no-renames", "-z", "--", ":(literal)"+scope)
	out, err := t.gitCmd(ctx, args...).Output()
	if err != nil {
		return nil, nil, err
	}
	for _, name := range strings.Split(string(out), "\x00") {
		path := filepath.Join(root, filepath.FromSlash(name))
		switch {
		case name == "":
		case permission.ReadDenied(ctx, path):
			denied = append(denied, name)
		case path != requested && credentialContent(path, t.pathValidator):
			credentials = append(credentials, name)
		}
	}
	return credentials, denied, nil
}

// actionableGitDiffSummary parses --name-status diff output and provides a
// structured summary with change counts and "Next:" hint.
func actionableGitDiffSummary(raw string) string {
	if raw == "" {
		return ""
	}
	lines := strings.Split(strings.TrimSpace(raw), "\n")
	var added, modified, deleted, renamed []string
	seen := map[string]bool{} // dedup same file appearing in multiple status lines

	for _, line := range lines {
		parts := strings.SplitN(line, "\t", 3)
		if len(parts) < 2 {
			continue
		}
		status := strings.TrimSpace(parts[0])
		file := parts[len(parts)-1] // last column is always the file

		// Handle rename: "R100\tsrc\t\tdst" → use dst
		file = strings.TrimSpace(file)
		if len(parts) == 3 {
			// rename: status | old name | new name
			file = strings.TrimSpace(parts[2])
		}

		switch {
		case strings.HasPrefix(status, "A"):
			if !seen[file] {
				added = append(added, file)
				seen[file] = true
			}
		case strings.HasPrefix(status, "D"):
			if !seen[file] {
				deleted = append(deleted, file)
				seen[file] = true
			}
		case strings.HasPrefix(status, "R") || strings.HasPrefix(status, "C"):
			if !seen[file] {
				renamed = append(renamed, file)
				seen[file] = true
			}
		default:
			if !seen[file] {
				modified = append(modified, file)
				seen[file] = true
			}
		}
	}

	var b strings.Builder
	b.WriteString("Actionable summary:\n")
	total := len(added) + len(modified) + len(deleted) + len(renamed)

	if total == 0 {
		b.WriteString("- No file-level changes detected.\n")
		b.WriteString("- Next: review the raw diff output below.\n")
		return b.String()
	}

	// Summary header
	parts := make([]string, 0, 4)
	if len(added) > 0 {
		parts = append(parts, fmt.Sprintf("%d added", len(added)))
	}
	if len(modified) > 0 {
		parts = append(parts, fmt.Sprintf("%d modified", len(modified)))
	}
	if len(deleted) > 0 {
		parts = append(parts, fmt.Sprintf("%d deleted", len(deleted)))
	}
	if len(renamed) > 0 {
		parts = append(parts, fmt.Sprintf("%d renamed", len(renamed)))
	}
	b.WriteString(fmt.Sprintf("- %d file(s) changed (%s):\n", total, strings.Join(parts, ", ")))

	// Show top files per category
	printDiffCategory(&b, "  Added", added, 5)
	printDiffCategory(&b, "  Modified", modified, 5)
	printDiffCategory(&b, "  Deleted", deleted, 5)
	printDiffCategory(&b, "  Renamed", renamed, 5)

	// Next hint
	b.WriteString("- Next: ")
	switch {
	case len(added) > 0 || len(modified) > 0:
		b.WriteString("read changed files to understand the scope of changes, then act on the findings.\n")
	case len(deleted) > 0:
		b.WriteString("verify the deleted files are intentionally removed, then commit.\n")
	default:
		b.WriteString("review the diff, then commit or continue working.\n")
	}
	b.WriteString("\n")
	return b.String()
}

func printDiffCategory(b *strings.Builder, label string, files []string, limit int) {
	if len(files) == 0 {
		return
	}
	if len(files) <= limit {
		fmt.Fprintf(b, "%s: %s\n", label, strings.Join(files, ", "))
	} else {
		fmt.Fprintf(b, "%s (%d): %s, ...\n", label, len(files), strings.Join(files[:limit], ", "))
	}
}
