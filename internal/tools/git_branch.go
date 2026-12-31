package tools

import (
	"bytes"
	"context"
	"fmt"
	"strings"

	"google.golang.org/genai"
)

// GitBranchTool manages git branches.
type GitBranchTool struct {
	workDir string
}

// NewGitBranchTool creates a new GitBranchTool instance.
func NewGitBranchTool(workDir string) *GitBranchTool {
	return &GitBranchTool{workDir: workDir}
}

func (t *GitBranchTool) Name() string { return "git_branch" }

func (t *GitBranchTool) Description() string {
	return "Manages git branches: list, create, delete, switch (checkout), and merge branches."
}

func (t *GitBranchTool) Declaration() *genai.FunctionDeclaration {
	return &genai.FunctionDeclaration{
		Name:        t.Name(),
		Description: t.Description(),
		Parameters: &genai.Schema{
			Type: genai.TypeObject,
			Properties: map[string]*genai.Schema{
				"action": {
					Type:        genai.TypeString,
					Description: "Branch action: 'list', 'create', 'delete', 'switch', 'merge', 'current'",
					Enum:        []string{"list", "create", "delete", "switch", "merge", "current"},
				},
				"name": {
					Type:        genai.TypeString,
					Description: "Branch name (for create, delete, switch, merge) or commit-ish (for switch)",
				},
				"from": {
					Type:        genai.TypeString,
					Description: "Base branch to create from (for create, default: current branch)",
				},
				"force": {
					Type:        genai.TypeBoolean,
					Description: "Force delete or force switch (discards local changes)",
				},
				"all": {
					Type:        genai.TypeBoolean,
					Description: "Show remote branches too (for list)",
				},
			},
			Required: []string{"action"},
		},
	}
}

func (t *GitBranchTool) Validate(args map[string]any) error {
	action, ok := GetString(args, "action")
	if !ok || action == "" {
		return NewValidationError("action", "is required")
	}

	switch action {
	case "create", "delete", "switch", "merge":
		name, _ := GetString(args, "name")
		if name == "" {
			return NewValidationError("name", "is required for "+action)
		}
	case "list", "current":
		// no extra params needed
	default:
		return NewValidationError("action", "must be one of: list, create, delete, switch, merge, current")
	}

	return nil
}

func (t *GitBranchTool) Execute(ctx context.Context, args map[string]any) (ToolResult, error) {
	action, _ := GetString(args, "action")

	switch action {
	case "list":
		return t.listBranches(ctx, args)
	case "create":
		return t.createBranch(ctx, args)
	case "delete":
		return t.deleteBranch(ctx, args)
	case "switch":
		return t.switchBranch(ctx, args)
	case "merge":
		return t.mergeBranch(ctx, args)
	case "current":
		return t.currentBranch(ctx)
	default:
		return NewErrorResult(fmt.Sprintf("unknown action: %s", action)), nil
	}
}

func (t *GitBranchTool) listBranches(ctx context.Context, args map[string]any) (ToolResult, error) {
	// Not "git branch": it also obeys branch.sort, and sorting by signature runs
	// the repository's gpg.program.
	cmdArgs := []string{"for-each-ref", "--sort=refname", "--format=%(refname)%00%(HEAD)%00%(refname:short) %(objectname:short) %(subject)", "refs/heads"}
	if GetBoolDefault(args, "all", false) {
		cmdArgs = append(cmdArgs, "refs/remotes")
	}

	cmd := newProcessGroupCommand(ctx, "git", cmdArgs...)
	cmd.Dir = t.workDir
	output, err := cmd.CombinedOutput()
	if err != nil {
		return NewErrorResult(fmt.Sprintf("git branch list failed: %s\n%s", err, string(output))), nil
	}

	var rows []string
	for _, line := range strings.Split(string(output), "\n") {
		parts := strings.SplitN(line, "\x00", 3)
		if len(parts) == 3 && strings.HasPrefix(parts[0], "refs/") {
			rows = append(rows, parts[1]+" "+strings.TrimRight(parts[2], " "))
		}
	}

	current, detached, err := t.checkoutHead(ctx)
	if err != nil {
		return NewErrorResult(fmt.Sprintf("could not resolve Git HEAD: %v", err)), nil
	}
	if detached != "" {
		current = "HEAD detached at " + detached
	}

	result := fmt.Sprintf("Branches (%d), current: %s\n\n", len(rows), current)
	if len(rows) > 0 {
		result += strings.Join(rows, "\n") + "\n"
	}
	return NewSuccessResult(result), nil
}

func (t *GitBranchTool) createBranch(ctx context.Context, args map[string]any) (ToolResult, error) {
	name, _ := GetString(args, "name")
	from, _ := GetString(args, "from")

	if !isValidGitRef(name) {
		return NewErrorResult("invalid branch name: must not start with '-'"), nil
	}

	cmdArgs := []string{"checkout", "-b", name}
	if from != "" {
		if !isValidGitRef(from) {
			return NewErrorResult("invalid git ref: must not start with '-'"), nil
		}
		cmdArgs = append(cmdArgs, from)
	}

	cmd, err := approvedGitCommand(ctx, t.workDir, cmdArgs...)
	if err != nil {
		return NewErrorResult(err.Error()), nil
	}
	output, err := cmd.CombinedOutput()
	if err != nil {
		return NewErrorResult(fmt.Sprintf("failed to create branch: %s\n%s", err, string(output))), nil
	}

	return NewSuccessResult(fmt.Sprintf("Created and switched to branch '%s'", name)), nil
}

func (t *GitBranchTool) deleteBranch(ctx context.Context, args map[string]any) (ToolResult, error) {
	name, _ := GetString(args, "name")
	force := GetBoolDefault(args, "force", false)

	if !isValidGitRef(name) {
		return NewErrorResult("invalid branch name: must not start with '-'"), nil
	}

	flag := "-d"
	if force {
		flag = "-D"
	}

	cmd, err := approvedGitCommand(ctx, t.workDir, "branch", flag, name)
	if err != nil {
		return NewErrorResult(err.Error()), nil
	}
	output, err := cmd.CombinedOutput()
	if err != nil {
		outStr := string(output)
		if strings.Contains(outStr, "not fully merged") {
			return NewErrorResult(fmt.Sprintf("branch '%s' is not fully merged. Use force=true to delete anyway.", name)), nil
		}
		return NewErrorResult(fmt.Sprintf("failed to delete branch: %s\n%s", err, outStr)), nil
	}

	return NewSuccessResult(fmt.Sprintf("Deleted branch '%s'", name)), nil
}

func (t *GitBranchTool) switchBranch(ctx context.Context, args map[string]any) (ToolResult, error) {
	name, _ := GetString(args, "name")
	force := GetBoolDefault(args, "force", false)

	if !isValidGitRef(name) {
		return NewErrorResult("invalid branch name: must not start with '-'"), nil
	}

	cmdArgs := []string{"checkout"}
	if force {
		cmdArgs = append(cmdArgs, "-f")
	}
	// Keep a missing ref from being interpreted as a path to restore.
	cmdArgs = append(cmdArgs, name, "--")

	cmd, err := approvedGitCommand(ctx, t.workDir, cmdArgs...)
	if err != nil {
		return NewErrorResult(err.Error()), nil
	}
	output, err := cmd.CombinedOutput()
	if err != nil {
		outStr := string(output)
		if strings.Contains(outStr, "local changes") {
			return NewErrorResult(fmt.Sprintf("cannot switch to '%s': you have local changes. Commit or stash them first, or use force=true.", name)), nil
		}
		return NewErrorResult(fmt.Sprintf("failed to switch branch: %s\n%s", err, outStr)), nil
	}

	branch, detached, err := t.checkoutHead(ctx)
	if err != nil {
		return NewSuccessResult(fmt.Sprintf("Checked out '%s'", name)), nil
	}
	if detached != "" {
		return NewSuccessResult(fmt.Sprintf("HEAD detached at %s", detached)), nil
	}
	return NewSuccessResult(fmt.Sprintf("Switched to branch '%s'", branch)), nil
}

func (t *GitBranchTool) mergeBranch(ctx context.Context, args map[string]any) (ToolResult, error) {
	name, _ := GetString(args, "name")

	if !isValidGitRef(name) {
		return NewErrorResult("invalid branch name: must not start with '-'"), nil
	}

	cmd, err := approvedGitCommand(ctx, t.workDir, "merge", name)
	if err != nil {
		return NewErrorResult(err.Error()), nil
	}
	output, err := cmd.CombinedOutput()
	outStr := strings.TrimSpace(string(output))

	if err != nil {
		if strings.Contains(outStr, "CONFLICT") {
			// Get conflict details
			conflictCmd := newProcessGroupCommand(ctx, "git", "diff", "--name-only", "--diff-filter=U")
			conflictCmd.Dir = t.workDir
			conflictOutput, _ := conflictCmd.Output()

			return NewErrorResult(fmt.Sprintf("Merge conflict when merging '%s'.\n\nConflicting files:\n%s\nResolve conflicts and commit, or run 'git merge --abort' to cancel.",
				name, strings.TrimSpace(string(conflictOutput)))), nil
		}
		return NewErrorResult(fmt.Sprintf("merge failed: %s\n%s", err, outStr)), nil
	}

	return NewSuccessResult(fmt.Sprintf("Merged '%s' into current branch.\n%s", name, outStr)), nil
}

func (t *GitBranchTool) checkoutHead(ctx context.Context) (branch, detached string, err error) {
	var stderr bytes.Buffer
	cmd := newProcessGroupCommand(ctx, "git", "branch", "--show-current")
	cmd.Dir = t.workDir
	cmd.Stderr = &stderr
	output, err := cmd.Output()
	if err != nil {
		return "", "", fmt.Errorf("git branch --show-current: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	if branch = strings.TrimSpace(string(output)); branch != "" {
		return branch, "", nil
	}
	stderr.Reset()
	cmd = newProcessGroupCommand(ctx, "git", "rev-parse", "--verify", "--short", "HEAD")
	cmd.Dir = t.workDir
	cmd.Stderr = &stderr
	output, err = cmd.Output()
	if err != nil {
		return "", "", fmt.Errorf("git rev-parse HEAD: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return "", strings.TrimSpace(string(output)), nil
}

func (t *GitBranchTool) currentBranch(ctx context.Context) (ToolResult, error) {
	branch, detached, err := t.checkoutHead(ctx)
	if err != nil {
		return NewErrorResult(fmt.Sprintf("could not resolve Git HEAD: %v", err)), nil
	}
	if detached != "" {
		return NewSuccessResult(fmt.Sprintf("HEAD detached at %s", detached)), nil
	}

	// Also get upstream info
	upstreamCmd := newProcessGroupCommand(ctx, "git", "rev-parse", "--abbrev-ref", branch+"@{upstream}")
	upstreamCmd.Dir = t.workDir
	upstreamOutput, upstreamErr := upstreamCmd.Output()

	result := fmt.Sprintf("Current branch: %s", branch)
	if upstreamErr == nil {
		upstream := strings.TrimSpace(string(upstreamOutput))
		result += fmt.Sprintf("\nTracking: %s", upstream)

		// Check ahead/behind
		abCmd := newProcessGroupCommand(ctx, "git", "rev-list", "--left-right", "--count", branch+"..."+upstream)
		abCmd.Dir = t.workDir
		abOutput, abErr := abCmd.Output()
		if abErr == nil {
			parts := strings.Fields(strings.TrimSpace(string(abOutput)))
			if len(parts) == 2 {
				result += fmt.Sprintf(" (ahead %s, behind %s)", parts[0], parts[1])
			}
		}
	}

	return NewSuccessResult(result), nil
}
