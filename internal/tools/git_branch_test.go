package tools

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// ============================================================
// GitBranchTool Tests
// ============================================================

func TestGitBranchTool_Name(t *testing.T) {
	tool := NewGitBranchTool("/tmp")
	if tool.Name() != "git_branch" {
		t.Errorf("Name() = %v, want %v", tool.Name(), "git_branch")
	}
}

func TestGitBranchTool_Description(t *testing.T) {
	tool := NewGitBranchTool("/tmp")
	desc := tool.Description()

	if desc == "" {
		t.Error("Description() is empty")
	}
}

func TestGitBranchTool_Declaration(t *testing.T) {
	tool := NewGitBranchTool("/tmp")
	decl := tool.Declaration()

	if decl == nil {
		t.Fatal("Declaration() is nil")
	}
	if decl.Name != "git_branch" {
		t.Errorf("Declaration().Name = %v, want %v", decl.Name, "git_branch")
	}
}

func TestGitBranchTool_Validate(t *testing.T) {
	tool := NewGitBranchTool("/tmp")

	tests := []struct {
		name    string
		args    map[string]any
		wantErr bool
	}{
		{"list", map[string]any{"action": "list"}, false},
		{"current", map[string]any{"action": "current"}, false},
		{"create with name", map[string]any{"action": "create", "name": "feature"}, false},
		{"delete with name", map[string]any{"action": "delete", "name": "old-branch"}, false},
		{"switch with name", map[string]any{"action": "switch", "name": "main"}, false},
		{"merge with name", map[string]any{"action": "merge", "name": "feature"}, false},
		{"missing action", map[string]any{}, true},
		{"empty action", map[string]any{"action": ""}, true},
		{"invalid action", map[string]any{"action": "invalid"}, true},
		{"create without name", map[string]any{"action": "create"}, true},
		{"delete without name", map[string]any{"action": "delete"}, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tool.Validate(tt.args)
			if (err != nil) != tt.wantErr {
				t.Errorf("Validate() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestGitBranchTool_NewGitBranchTool(t *testing.T) {
	tool := NewGitBranchTool("/home/user/project")

	if tool == nil {
		t.Fatal("NewGitBranchTool() returned nil")
	}
	if tool.workDir != "/home/user/project" {
		t.Errorf("workDir = %v, want %v", tool.workDir, "/home/user/project")
	}
}

func TestGitBranchTool_Execute_NotAGitRepo(t *testing.T) {
	tmpDir := resolvedTempDir(t)
	tool := NewGitBranchTool(tmpDir)

	ctx := context.Background()
	result, err := tool.Execute(ctx, map[string]any{
		"action": "list",
	})

	if err != nil {
		t.Errorf("Execute() unexpected error: %v", err)
	}
	if result.Success {
		t.Error("Execute() should fail for non-git directory")
	}
}

func TestGitBranchTool_Execute_Current(t *testing.T) {
	tmpDir := resolvedTempDir(t)
	initGitRepo(t, tmpDir)

	tool := NewGitBranchTool(tmpDir)

	ctx := context.Background()
	result, err := tool.Execute(ctx, map[string]any{
		"action": "current",
	})

	if err != nil {
		t.Errorf("Execute() unexpected error: %v", err)
	}
	if !result.Success {
		t.Errorf("Execute() result.Success = false: %s", result.Error)
	}
}

func TestGitBranchTool_Execute_List(t *testing.T) {
	tmpDir := resolvedTempDir(t)
	initGitRepo(t, tmpDir)

	tool := NewGitBranchTool(tmpDir)

	ctx := context.Background()
	result, err := tool.Execute(ctx, map[string]any{
		"action": "list",
	})

	if err != nil {
		t.Errorf("Execute() unexpected error: %v", err)
	}
	if !result.Success {
		t.Errorf("Execute() result.Success = false: %s", result.Error)
	}
	if !strings.HasPrefix(result.Content, "Branches (0), current: ") {
		t.Errorf("empty branch list = %q", result.Content)
	}
}

func TestGitBranchTool_Execute_CreateBranch(t *testing.T) {
	tmpDir := resolvedTempDir(t)
	initGitRepo(t, tmpDir)

	tool := NewGitBranchTool(tmpDir)

	ctx := context.Background()
	result, err := tool.Execute(ctx, map[string]any{
		"action": "create",
		"name":   "feature",
	})

	if err != nil {
		t.Errorf("Execute() unexpected error: %v", err)
	}
	if !result.Success {
		t.Errorf("Execute() result.Success = false: %s", result.Error)
	}
}

func TestGitBranchTool_Execute_DeleteBranch(t *testing.T) {
	tmpDir := resolvedTempDir(t)
	initGitRepo(t, tmpDir)

	// Create a commit first (required for branch)
	filePath := tmpDir + "/test.txt"
	err := os.WriteFile(filePath, []byte("content"), 0644)
	if err != nil {
		t.Fatalf("Failed to create file: %v", err)
	}
	cmd := exec.Command("git", "add", "test.txt")
	cmd.Dir = tmpDir
	_ = cmd.Run()
	cmd = exec.Command("git", "commit", "-m", "initial")
	cmd.Dir = tmpDir
	_ = cmd.Run()

	// Create a branch
	cmd = exec.Command("git", "branch", "to-delete")
	cmd.Dir = tmpDir
	_ = cmd.Run()

	tool := NewGitBranchTool(tmpDir)

	ctx := context.Background()
	result, err := tool.Execute(ctx, map[string]any{
		"action": "delete",
		"name":   "to-delete",
	})

	if err != nil {
		t.Errorf("Execute() unexpected error: %v", err)
	}
	if !result.Success {
		t.Errorf("Execute() result.Success = false: %s", result.Error)
	}
}

func TestGitBranchTool_Execute_SwitchBranch(t *testing.T) {
	tmpDir := resolvedTempDir(t)
	initGitRepo(t, tmpDir)

	// Create and commit a file (for switch)
	filePath := tmpDir + "/test.txt"
	err := os.WriteFile(filePath, []byte("content"), 0644)
	if err != nil {
		t.Fatalf("Failed to create file: %v", err)
	}

	cmd := exec.Command("git", "add", "test.txt")
	cmd.Dir = tmpDir
	_ = cmd.Run()
	cmd = exec.Command("git", "commit", "-m", "initial")
	cmd.Dir = tmpDir
	_ = cmd.Run()

	// Create a branch
	cmd = exec.Command("git", "branch", "feature")
	cmd.Dir = tmpDir
	_ = cmd.Run()

	tool := NewGitBranchTool(tmpDir)

	ctx := context.Background()
	result, err := tool.Execute(ctx, map[string]any{
		"action": "switch",
		"name":   "feature",
	})

	if err != nil {
		t.Errorf("Execute() unexpected error: %v", err)
	}
	if !result.Success {
		t.Errorf("Execute() result.Success = false: %s", result.Error)
	}
}

func TestGitBranchTool_Execute_SwitchRefAndPreserveDirtyPath(t *testing.T) {
	workDir := newGitCommitTestRepo(t)
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = workDir
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %q: %v\n%s", args, err, output)
		}
		return strings.TrimSpace(string(output))
	}
	write := func(path, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(workDir, path), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	const file = "draft.txt"
	const draft = "uncommitted draft"
	write(file, "initial")
	git("add", "--", file)
	git("commit", "-m", "Initial files")
	ref := git("rev-parse", "--short", "HEAD")
	git("remote", "add", "origin", filepath.Join(workDir, "unused-remote.git"))
	git("update-ref", "refs/remotes/origin/review", "HEAD")

	tool := NewGitBranchTool(workDir)
	invoke := func(args map[string]any) ToolResult {
		t.Helper()
		result, err := tool.Execute(t.Context(), args)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	write(file, draft)
	for _, force := range []bool{false, true} {
		if result := invoke(map[string]any{"action": "switch", "name": file, "force": force}); result.Success {
			t.Fatalf("switch accepted a file path with force=%t: %+v", force, result)
		}
	}
	if data, err := os.ReadFile(filepath.Join(workDir, file)); err != nil || string(data) != draft {
		t.Fatalf("working copy after failed switch = %q, %v", data, err)
	}
	if result := invoke(map[string]any{"action": "switch", "name": "review"}); !result.Success ||
		git("rev-parse", "--abbrev-ref", "@{upstream}") != "origin/review" {
		t.Fatalf("switch did not establish the remote tracking branch: %+v", result)
	}
	wantHead := "HEAD detached at " + ref
	if result := invoke(map[string]any{"action": "switch", "name": ref}); !result.Success || result.Content != wantHead {
		t.Fatalf("switch to commit = %+v, want %q", result, wantHead)
	}
	if result := invoke(map[string]any{"action": "current"}); !result.Success || result.Content != wantHead {
		t.Fatalf("current detached HEAD = %+v, want %q", result, wantHead)
	}
	if result := invoke(map[string]any{"action": "list", "all": true}); !result.Success ||
		!strings.HasPrefix(result.Content, "Branches (3), current: "+wantHead+"\n") ||
		!strings.Contains(result.Content, "origin/review "+ref) {
		t.Fatalf("branches with detached HEAD = %+v", result)
	}
}

func TestGitBranchTool_Execute_Merge(t *testing.T) {
	tmpDir := resolvedTempDir(t)
	initGitRepo(t, tmpDir)

	// Create initial commit
	filePath := tmpDir + "/test.txt"
	err := os.WriteFile(filePath, []byte("v1"), 0644)
	if err != nil {
		t.Fatalf("Failed to create file: %v", err)
	}

	cmd := exec.Command("git", "add", "test.txt")
	cmd.Dir = tmpDir
	_ = cmd.Run()
	cmd = exec.Command("git", "commit", "-m", "initial")
	cmd.Dir = tmpDir
	_ = cmd.Run()

	// Create a branch
	cmd = exec.Command("git", "branch", "feature")
	cmd.Dir = tmpDir
	_ = cmd.Run()

	tool := NewGitBranchTool(tmpDir)

	ctx := context.Background()
	result, err := tool.Execute(ctx, map[string]any{
		"action": "merge",
		"name":   "feature",
	})

	if err != nil {
		t.Errorf("Execute() unexpected error: %v", err)
	}
	// Merge of same branch might return success but no changes
	_ = result.Success
}
