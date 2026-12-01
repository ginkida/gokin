package hooks

import (
	"path/filepath"
	"strings"
	"testing"

	"gokin/internal/claudesources"
)

func TestClaudeMainAgentSettingUsesAuthorizedLaunchSources(t *testing.T) {
	root := t.TempDir()
	user := filepath.Join(root, "user")
	project := filepath.Join(root, "work")
	managed := filepath.Join(root, "managed")
	other := filepath.Join(root, "registered")
	userPath := filepath.Join(user, "settings.json")
	projectPath := filepath.Join(project, ".claude", "settings.json")
	localPath := filepath.Join(project, ".claude", "settings.local.json")
	managedPath := filepath.Join(managed, "managed-settings.json")
	dropIn := filepath.Join(managed, "managed-settings.d", "99-agent.json")

	manager := NewManager(false, project)
	manager.ConfigureClaudeManagedSettings(managed)
	manager.ConfigureClaudeSettings(project, user, false)
	writeClaudeSettingsTestFile(t, userPath, map[string]any{"agent": "user-review"})
	writeClaudeSettingsTestFile(t, projectPath, map[string]any{"agent": "project-review"})
	writeClaudeSettingsTestFile(t, filepath.Join(other, ".claude", "settings.local.json"), map[string]any{"agent": "other-review"})

	check := func(want string) {
		t.Helper()
		got, err := manager.ClaudeMainAgentSetting()
		if err != nil || got != want {
			t.Fatalf("configured agent = %q, %v; want %q", got, err, want)
		}
	}
	check("user-review")
	manager.ConfigureClaudeSettings(project, user, true)
	manager.ConfigureClaudeRepositoryDirs([]string{other})
	check("project-review")
	writeClaudeSettingsTestFile(t, localPath, map[string]any{"agent": "local-review"})
	check("local-review")
	if got, err := manager.ClaudeMainAgentSettingWithFlag("flag-review"); got != "flag-review" || err != nil {
		t.Fatalf("flag agent = %q, %v", got, err)
	}
	projectOnly, err := claudesources.Parse("project")
	if err != nil {
		t.Fatal(err)
	}
	manager.ConfigureClaudeSettingSources(projectOnly)
	check("project-review")
	noOrdinary, err := claudesources.Parse("")
	if err != nil {
		t.Fatal(err)
	}
	manager.ConfigureClaudeSettingSources(noOrdinary)
	check("")
	writeClaudeSettingsTestFile(t, managedPath, map[string]any{"agent": "managed-review"})
	check("managed-review")
	writeClaudeSettingsTestFile(t, dropIn, map[string]any{"agent": "drop-in-review"})
	check("drop-in-review")
	if got, err := manager.ClaudeMainAgentSettingWithFlag("flag-review"); got != "drop-in-review" || err != nil {
		t.Fatalf("managed agent over flag = %q, %v", got, err)
	}
	writeClaudeSettingsTestFile(t, dropIn, map[string]any{"agent": 123})
	if got, err := manager.ClaudeMainAgentSetting(); got != "" || err == nil || !strings.Contains(err.Error(), "agent must be") {
		t.Fatalf("bad managed agent = %q, %v", got, err)
	}
}
