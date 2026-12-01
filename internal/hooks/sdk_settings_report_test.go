package hooks

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

func TestSDKFileSettingsProjectsManagedDropInsAndRedacts(t *testing.T) {
	root := t.TempDir()
	user, managed := filepath.Join(root, "user"), filepath.Join(root, "managed")
	manager := NewManager(true, root)
	manager.ConfigureClaudeSettings(root, user, false)
	manager.ConfigureClaudeManagedSettings(managed)
	writeClaudeSettingsTestFile(t, filepath.Join(user, "settings.json"), map[string]any{
		"agent": "reviewer", "env": map[string]string{"TOKEN": "FIXTURE_ENV"}, "allowManagedHooksOnly": true,
	})
	writeClaudeSettingsTestFile(t, filepath.Join(managed, "managed-settings.json"), map[string]any{
		"disableAllHooks": true,
		"hooks": map[string]any{
			"PreToolUse":  []any{map[string]any{"hooks": []any{map[string]any{"type": "command", "command": "printf REMOVE"}}}},
			"PostToolUse": []any{map[string]any{"hooks": []any{map[string]any{"type": "http", "url": "https://example.invalid/FIXTURE_URL", "headers": map[string]string{"Authorization": "FIXTURE_HEADER"}}}}},
		},
	})
	writeClaudeSettingsTestFile(t, filepath.Join(managed, "managed-settings.d", "99-clear.json"), map[string]any{
		"disableAllHooks": nil,
		"hooks":           map[string]any{"PreToolUse": nil},
	})
	sources, policy, failures := manager.SDKFileSettings()
	if len(failures) > 0 || len(sources) != 1 || sources[0].Source != "userSettings" || string(sources[0].Settings["agent"]) != `"reviewer"` || len(sources[0].Settings) != 1 {
		t.Fatalf("sources=%v policy=%v errors=%v", sources, policy, failures)
	}
	raw, err := json.Marshal(policy)
	if err != nil || string(raw) != `{"hooks":{"PostToolUse":[{"hooks":[{"type":"http"}]}]}}` || strings.Contains(string(raw), "FIXTURE") {
		t.Fatalf("policy = %s, %v", raw, err)
	}
}
