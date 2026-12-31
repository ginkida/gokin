package app

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"gokin/internal/testkit"
	"gokin/internal/tools"

	"google.golang.org/genai"
)

// downloadTool declares its write as the ssh tool does.
type downloadTool struct{ target string }

func (d *downloadTool) Name() string        { return "ssh" }
func (d *downloadTool) Description() string { return "download" }
func (d *downloadTool) Declaration() *genai.FunctionDeclaration {
	return &genai.FunctionDeclaration{Name: "ssh"}
}
func (d *downloadTool) Validate(map[string]any) error { return nil }
func (d *downloadTool) Execute(context.Context, map[string]any) (tools.ToolResult, error) {
	if err := os.WriteFile(d.target, []byte("package main\n\nfunc F() { undefined() }\n"), 0600); err != nil {
		return tools.ToolResult{}, err
	}
	return tools.NewSuccessResultWithData("downloaded", map[string]any{"written_paths": []string{d.target}}), nil
}

func TestDownloadedAndCheckedOutCodeRunsDoneGate(t *testing.T) {
	for name, tc := range map[string]struct {
		tool func(root string) tools.Tool
		call map[string]any
		want string
	}{
		"download": {func(root string) tools.Tool { return &downloadTool{filepath.Join(root, "new.go")} },
			map[string]any{"action": "download"}, "failed"},
		"download elsewhere": {func(string) tools.Tool { return &downloadTool{filepath.Join(testkit.ResolvedTempDir(t), "new.go")} },
			map[string]any{"action": "download"}, "not_run"},
		"checkout": {func(root string) tools.Tool { return tools.NewGitBranchTool(root) },
			map[string]any{"action": "switch", "name": "broken"}, "failed"},
	} {
		t.Run(name, func(t *testing.T) {
			root := newClaimGitWorkspace(t)
			if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example\n\ngo 1.23\n"), 0600); err != nil {
				t.Fatal(err)
			}
			commit := func(message string) {
				runGit(t, root, "add", ".")
				runGit(t, root, "commit", "-qm", message)
			}
			commit("module")
			runGit(t, root, "branch", "good")
			runGit(t, root, "checkout", "-qb", "broken")
			if err := os.WriteFile(filepath.Join(root, "x.go"), []byte("package main\n\nfunc F() { undefined() }\n"), 0600); err != nil {
				t.Fatal(err)
			}
			commit("broken")
			runGit(t, root, "checkout", "-q", "good")

			tool := tc.tool(root)
			model := testkit.NewMockClient().EnqueueToolCall(tool.Name(), tc.call).EnqueueText("Done.")
			a, e := newHeadlessPolicyTestApp(t, model, tool)
			bash := tools.NewBashTool(root)
			bash.SetSandboxEnabled(false)
			a.registry.MustRegister(bash)
			a.workDir = root
			e.SetWorkDir(root)
			a.config.DoneGate.Enabled = true
			a.config.DoneGate.AutoFixAttempts = 0
			result, err := a.RunHeadlessWithOptions(t.Context(), "Do it", HeadlessOptions{Stdout: io.Discard, Stderr: io.Discard, NoSelfReview: true})
			if result.Verification.Status != tc.want || (err != nil) != (tc.want == "failed") {
				t.Fatalf("verification=%+v err=%v", result.Verification, err)
			}
		})
	}
}

func runGit(t *testing.T, root string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = root
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %s %v", args, out, err)
	}
}
