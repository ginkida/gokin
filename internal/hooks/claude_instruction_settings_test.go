package hooks

import (
	"path/filepath"
	"slices"
	"testing"

	"gokin/internal/claudesources"
)

func TestClaudeInstructionPolicyUsesSelectedFilesAndManagedPrecedence(t *testing.T) {
	root := t.TempDir()
	work, user, managed := filepath.Join(root, "work"), filepath.Join(root, "user"), filepath.Join(root, "managed")
	options := func(id string, mode ClaudeInstructionMode) map[string]any {
		return map[string]any{id: map[string]any{"options": map[string]any{"instructionFiles": mode}}}
	}
	writeClaudeSettingsTestFile(t, filepath.Join(work, ".claude", "settings.json"), map[string]any{
		"pluginConfigs":    options(currentInstructionPlugin, ClaudeInstructionManagedOnly),
		"claudeMdExcludes": []string{"**/project/AGENTS.md"},
	})
	writeClaudeSettingsTestFile(t, filepath.Join(user, "settings.json"), map[string]any{
		"pluginConfigs":    options(legacyInstructionPlugin, ClaudeInstructionBoth),
		"claudeMdExcludes": []string{"**/user/AGENTS.md"},
	})
	check := func(sources claudesources.Selection, want ClaudeInstructionMode, excludes ...string) {
		t.Helper()
		got, err := ReadClaudeInstructionPolicy(work, user, managed, sources)
		if err != nil || got.Mode != want || !slices.Equal(got.Exclude, excludes) {
			t.Fatalf("instruction policy = %+v, %v; want %v %v", got, err, want, excludes)
		}
	}
	check(0, ClaudeInstructionBoth, "**/user/AGENTS.md", "**/project/AGENTS.md")
	projectOnly, err := claudesources.Parse("project")
	if err != nil {
		t.Fatal(err)
	}
	check(projectOnly, ClaudeInstructionFallback, "**/project/AGENTS.md")
	writeClaudeSettingsTestFile(t, filepath.Join(managed, "managed-settings.d", "10-instructions.json"), map[string]any{
		"pluginConfigs":    options(currentInstructionPlugin, ClaudeInstructionManagedOnly),
		"claudeMdExcludes": []string{"**/managed/AGENTS.md"},
	})
	check(projectOnly, ClaudeInstructionManagedOnly, "**/project/AGENTS.md", "**/managed/AGENTS.md")
	none, err := claudesources.Parse("")
	if err != nil {
		t.Fatal(err)
	}
	check(none, ClaudeInstructionManagedOnly, "**/managed/AGENTS.md")
}
