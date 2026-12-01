package context

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"gokin/internal/claudesources"
)

func TestProjectInstructionsSurviveLargeExternalClaudeSources(t *testing.T) {
	for _, tc := range []struct {
		name         string
		files        []string
		lines        int
		projectLines int
	}{
		{"user instructions", []string{".claude/CLAUDE.md"}, 1000, 235},
		{"user rules", []string{".claude/rules/base.md"}, 1000, 235},
		{"outside repository", []string{"CLAUDE.md"}, 1000, 235},
		{"combined sources", []string{".claude/CLAUDE.md", ".claude/rules/a.md", ".claude/rules/b.md", ".claude/rules/c.md", "CLAUDE.md"}, 220, 370},
		{"small sources", []string{".claude/CLAUDE.md", ".claude/rules/base.md", "CLAUDE.md"}, 1, 235},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := resolvedInstructionTempDir(t)
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, ".claude"))
			repo := filepath.Join(home, "repo")
			if err := os.MkdirAll(filepath.Join(repo, ".git"), 0700); err != nil {
				t.Fatal(err)
			}
			write := func(base, path, content string) {
				t.Helper()
				path = filepath.Join(base, path)
				if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(content), 0600); err != nil {
					t.Fatal(err)
				}
			}
			for _, path := range tc.files {
				write(home, path, "# External rules\nEXTERNAL_START\n"+strings.Repeat("External instruction ü.\n", tc.lines)+"EXTERNAL_END_"+path)
			}
			write(repo, "GOKIN.md", "# Repository rules\n"+strings.Repeat("Repository instruction.\n", tc.projectLines)+"REPOSITORY_RULES_END")
			memory := NewProjectMemory(repo)
			if err := memory.Load(); err != nil {
				t.Fatal(err)
			}
			builder := NewPromptBuilder(repo, &ProjectInfo{Type: ProjectTypeGo, Name: "fixture"})
			builder.SetProjectMemory(memory)
			for _, prompt := range []struct {
				name string
				text string
			}{
				{"foreground", builder.Build()},
				{"approved plan", builder.BuildPlanExecutionPrompt("Plan", "", nil)},
				{"delegated", builder.BuildSubAgentPrompt()},
			} {
				if !strings.Contains(prompt.text, "REPOSITORY_RULES_END") {
					t.Errorf("%s prompt lost repository instructions (length %d)", prompt.name, len(prompt.text))
				}
				if !strings.Contains(prompt.text, "EXTERNAL_START") || !utf8.ValidString(prompt.text) {
					t.Errorf("%s prompt lost external instructions or split UTF-8", prompt.name)
				}
				if tc.lines > 1 && !strings.Contains(prompt.text, "[External Claude instructions compacted]") {
					t.Errorf("%s prompt omitted the compaction marker", prompt.name)
				}
				if tc.lines == 1 {
					for _, path := range tc.files {
						if !strings.Contains(prompt.text, "EXTERNAL_END_"+path) {
							t.Errorf("%s prompt lost small source %s", prompt.name, path)
						}
					}
				}
			}
		})
	}
}

func TestClaudeScopedRuleBaseGlobAndSelection(t *testing.T) {
	root := t.TempDir()
	user := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", user)
	write := func(base, path, text string) {
		t.Helper()
		path = filepath.Join(base, path)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(root, ".claude/rules/deep/project.md", "---\npaths: '/*.md, {src,lib}/**/*.{ts,tsx}'\n---\nPROJECT_RULE")
	write(root, ".claude/rules/deep/invalid.md", "---\npaths: ['bad[/**', '**/*.go']\n---\nVALID_REMAINDER")
	write(root, ".claude/rules/empty.md", "---\npaths: []\n---\nNEVER_GLOBAL")
	write(root, ".claude/rules/global.md", "---\nother: unused\n---\nGLOBAL_RULE")
	write(user, "rules/user.md", "---\npaths: ['*.md']\n---\nUSER_RULE")
	for _, name := range []string{"index.md", "src/a.ts", "src/deep/index.md", "lib/a.tsx", "lib/a.go"} {
		write(root, name, "")
	}
	alias := filepath.Join(t.TempDir(), "work")
	if err := os.Symlink(root, alias); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	memory := NewProjectMemory(alias)
	if err := memory.Load(); err != nil {
		t.Fatal(err)
	}
	if text := memory.GetInstructions(); !strings.Contains(text, "GLOBAL_RULE") ||
		strings.Contains(text, "PROJECT_RULE") || strings.Contains(text, "USER_RULE") || strings.Contains(text, "NEVER_GLOBAL") {
		t.Fatalf("unexpected startup instruction selection")
	}
	for _, tc := range []struct {
		path string
		want []string
	}{
		{"index.md", []string{"PROJECT_RULE", "USER_RULE"}},
		{"src/a.ts", []string{"PROJECT_RULE"}},
		{"src/deep/index.md", []string{"USER_RULE"}},
		{"lib/a.tsx", []string{"PROJECT_RULE"}},
		{"lib/a.go", []string{"VALID_REMAINDER"}},
		{"src/new.ts", []string{"PROJECT_RULE"}},
		{"../index.md", nil},
	} {
		var got []string
		for _, rule := range memory.MatchingPathRules(filepath.Join(alias, tc.path)) {
			got = append(got, rule.Text)
		}
		slices.Sort(got)
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s matched %v, want %v", tc.path, got, tc.want)
		}
	}
	onlyLocal, err := claudesources.Parse("local")
	if err != nil {
		t.Fatal(err)
	}
	excluded := NewProjectMemoryWithClaudeSources(root, onlyLocal)
	_ = excluded.Load()
	if got := excluded.MatchingPathRules(filepath.Join(root, "index.md")); len(got) != 0 {
		t.Fatalf("excluded rules appeared: %v", got)
	}
}

func TestClaudeProjectOnlyCannotImportUserRulesFromHomeAncestor(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	user := filepath.Join(home, ".claude")
	t.Setenv("CLAUDE_CONFIG_DIR", user)
	repo := filepath.Join(home, "project")
	for _, dir := range []string{filepath.Join(user, "rules"), repo} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for file, text := range map[string]string{
		filepath.Join(user, "CLAUDE.md"):          "USER_INSTRUCTION",
		filepath.Join(user, "rules", "scoped.md"): "---\npaths: ['**/*.go']\n---\nUSER_RULE",
		filepath.Join(repo, "CLAUDE.md"):          "PROJECT_INSTRUCTION",
	} {
		if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	project, err := claudesources.Parse("project")
	if err != nil {
		t.Fatal(err)
	}
	memory := NewProjectMemoryWithClaudeSources(repo, project)
	_ = memory.Load()
	if text := memory.GetInstructions(); strings.Contains(text, "USER_INSTRUCTION") || !strings.Contains(text, "PROJECT_INSTRUCTION") {
		t.Fatal("project selection crossed the user instruction boundary")
	}
	if rules := memory.MatchingPathRules(filepath.Join(repo, "main.go")); len(rules) != 0 {
		t.Fatal("project selection crossed the user rule boundary")
	}
}
