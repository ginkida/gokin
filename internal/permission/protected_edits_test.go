package permission

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gokin/internal/testkit"
)

func acceptEditsManagers() map[string]*Manager {
	native := DefaultRules()
	for _, tool := range acceptEditsRuleTools {
		native.SetPolicy(tool, LevelAllow)
	}
	sdk := NewManager(DefaultRules(), true)
	sdk.SetSDKMode("acceptEdits")
	return map[string]*Manager{"native": NewManager(native, true), "sdk": sdk}
}

func TestAcceptEditsAsksForProjectSetup(t *testing.T) {
	work := testkit.ResolvedTempDir(t)
	for _, dir := range []string{".gokin", ".claude", "docs"} {
		if err := os.Mkdir(filepath.Join(work, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(work, ".mcp.json"), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(".gokin", filepath.Join(work, "alias")); err != nil {
		t.Fatal(err)
	}
	ctx := ContextWithWorkDir(context.Background(), work)
	for mode, m := range acceptEditsManagers() {
		for _, tc := range []struct {
			tool string
			args map[string]any
			asks bool
		}{
			{"write", map[string]any{"file_path": ".gokin/hooks.yaml"}, true},
			{"write", map[string]any{"file_path": filepath.Join(work, ".Claude", "settings.json")}, true},
			{"write", map[string]any{"file_path": "alias/hooks.yaml"}, true},
			{"edit", map[string]any{"file_path": ".mcp.json"}, true},
			{"copy", map[string]any{"source": "docs/a", "destination": ".mcp.json"}, true},
			{"move", map[string]any{"source": "docs", "destination": ".claude/skills/x"}, true},
			{"delete", map[string]any{"path": ".claude/settings.json"}, true},
			{"mkdir", map[string]any{"path": ".claude/skills"}, true},
			{"batch", map[string]any{"operation": "replace", "files": []any{"docs/a", ".mcp.json"}}, true},
			{"write", map[string]any{"file_path": ".mcp.j\u017fon"}, true},
			{"write", map[string]any{"file_path": ".github/workflows/ci.yml"}, true},
			{"refactor", map[string]any{"operation": "rename", "pattern": ".github/*.yml"}, true},
			{"write", map[string]any{"file_path": "docs/hooks.yaml"}, false},
			{"edit", map[string]any{"file_path": "CLAUDE.md"}, false},
			{"write", map[string]any{"file_path": ".gokin/notes.md"}, false},
			{"edit", map[string]any{"file_path": ".gitignore"}, false},
			{"copy", map[string]any{"source": ".mcp.json", "destination": "docs/example.json"}, false},
			{"batch", map[string]any{"operation": "replace", "pattern": "**/*.go"}, false},
		} {
			response, _ := m.Check(ctx, tc.tool, tc.args)
			if response.Allowed == tc.asks {
				t.Errorf("%s: %s %v: %+v", mode, tc.tool, tc.args, response)
			}
			if tc.asks && !strings.Contains(response.Reason, "--allowed-tools 'Edit(") {
				t.Errorf("%s: %s %v does not say how to allow it: %q", mode, tc.tool, tc.args, response.Reason)
			}
		}
	}
}

func TestAcceptEditsProjectSetupCanBeApproved(t *testing.T) {
	work := testkit.ResolvedTempDir(t)
	ctx := ContextWithWorkDir(context.Background(), work)
	args := map[string]any{"file_path": ".gokin/hooks.yaml"}
	for mode, m := range acceptEditsManagers() {
		calls := 0
		m.SetPromptHandler(func(context.Context, *Request) (Decision, error) { calls++; return DecisionAllowSession, nil })
		for range 2 {
			if response, err := m.Check(ctx, "write", args); err != nil || !response.Allowed {
				t.Fatalf("%s: %+v %v", mode, response, err)
			}
		}
		if calls != 1 {
			t.Errorf("%s: prompts=%d", mode, calls)
		}
		m.SetRunToolRules([]string{"edit(./.gokin/hooks.yaml)"}, nil)
		if response, _ := m.Check(ctx, "write", args); !response.Allowed || calls != 1 {
			t.Errorf("%s: the explicit rule still asks: %+v prompts=%d", mode, response, calls)
		}
	}
}

// A managed worktree lives below .claude/worktrees; its own files are ordinary.
func TestAcceptEditsInsideManagedWorktree(t *testing.T) {
	work := filepath.Join(testkit.ResolvedTempDir(t), ".claude", "worktrees", "one")
	if err := os.MkdirAll(work, 0700); err != nil {
		t.Fatal(err)
	}
	ctx := ContextWithWorkDir(context.Background(), work)
	for mode, m := range acceptEditsManagers() {
		if response, _ := m.Check(ctx, "write", map[string]any{"file_path": "main.go"}); !response.Allowed {
			t.Errorf("%s: %+v", mode, response)
		}
		if response, _ := m.Check(ctx, "write", map[string]any{"file_path": ".mcp.json"}); response.Allowed {
			t.Errorf("%s: worktree setup accepted", mode)
		}
	}
}

// Allowing one tool in the configuration is an explicit choice, not the mode.
func TestExplicitWritePolicyIsNotAcceptEdits(t *testing.T) {
	m := NewManager(NewRulesFromConfig("ask", map[string]string{"write": "allow"}), true)
	ctx := ContextWithWorkDir(context.Background(), testkit.ResolvedTempDir(t))
	if response, _ := m.Check(ctx, "write", map[string]any{"file_path": ".mcp.json"}); !response.Allowed {
		t.Fatalf("%+v", response)
	}
}
