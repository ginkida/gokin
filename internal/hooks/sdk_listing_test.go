package hooks

import (
	"path/filepath"
	"testing"
)

func TestSDKHookListingKeepsManagedDetailsPrivate(t *testing.T) {
	root := t.TempDir()
	managed := filepath.Join(root, "managed")
	manager := NewManager(true, root)
	manager.ConfigureClaudeSettings(root, "", false)
	manager.ConfigureClaudeManagedSettings(managed)
	flags, err := PrepareClaudeFlagHooks([]byte(`{"PreToolUse":[{"hooks":[{"type":"command","command":"printf FLAG"}]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	manager.ConfigureClaudeFlagHooks(flags)
	path := filepath.Join(managed, "managed-settings.json")
	writeClaudeSettingsTestFile(t, path, map[string]any{
		"allowManagedHooksOnly": true,
		"hooks": map[string]any{"PreToolUse": []any{
			map[string]any{"hooks": []any{map[string]any{"type": "command", "command": "printf MANAGED"}}},
		}},
	})
	listing := manager.SDKListing(false, nil)
	policy := listing["policy"].(sdkHookListingPolicy)
	if !policy.ManagedOnly || policy.PolicyHookCount != 1 || len(listing["hooks"].([]sdkHookRow)) != 0 {
		t.Fatalf("managed-only listing = %+v", listing)
	}

	writeClaudeSettingsTestFile(t, path, map[string]any{"allowManagedHooksOnly": "bad"})
	listing = manager.SDKListing(false, nil)
	policy = listing["policy"].(sdkHookListingPolicy)
	if !policy.PolicyUnreadable || listing["errors"] == nil || len(listing["hooks"].([]sdkHookRow)) != 0 {
		t.Fatalf("unreadable policy listing = %+v", listing)
	}
}
