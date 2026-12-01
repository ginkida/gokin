package hooks

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestClaudeFlagHooksHonorNativeAndManagedPolicy(t *testing.T) {
	root := t.TempDir()
	workspace := filepath.Join(root, "workspace")
	managed := filepath.Join(root, "managed")
	manager := NewManager(false, workspace)
	manager.ConfigureClaudeSettings(workspace, "", false)
	manager.ConfigureClaudeManagedSettings(managed)

	prepare := func(raw string) *ClaudeFlagHooks {
		t.Helper()
		layer, err := PrepareClaudeFlagHooks([]byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		return layer
	}
	manager.ConfigureClaudeFlagHooks(prepare(`{"PreToolUse":[{"matcher":"Write","hooks":[{"type":"command","command":"printf LAUNCH"}]}]}`))
	manager.SetSDKFlagHooks(prepare(`{"PreToolUse":[{"matcher":"Write","hooks":[{"type":"command","command":"printf LIVE"}]}]}`))
	check := func(want ...string) {
		t.Helper()
		if err := manager.CheckReady(); err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, hook := range manager.GetHooks() {
			if hook.Claude != nil && hook.Type == PreTool && manager.HookEnabled(hook) {
				got = append(got, strings.TrimPrefix(hook.Claude.Command, "printf "))
			}
		}
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Fatalf("active hooks = %v, want %v", got, want)
		}
	}
	check()
	manager.SetEnabled(true)
	check("LAUNCH", "LIVE")
	revision := manager.ExecutionRevision()
	manager.SetSDKFlagHooks(prepare(`{"PreToolUse":[{"matcher":"Write","hooks":[{"type":"command","command":"printf NEW"}]}]}`))
	check("LAUNCH", "NEW")
	if err := manager.CheckExecutionRevision(revision); err != nil {
		t.Fatalf("a live SDK change canceled an already checked invocation: %v", err)
	}
	path := filepath.Join(managed, "managed-settings.json")
	managedHooks := map[string]any{"PreToolUse": []any{
		map[string]any{"matcher": "Write", "hooks": []any{map[string]any{"type": "command", "command": "printf POLICY"}}},
	}}
	writeClaudeSettingsTestFile(t, path, map[string]any{"allowManagedHooksOnly": true, "hooks": managedHooks})
	check("POLICY")
	if err := manager.CheckExecutionRevision(revision); err == nil {
		t.Fatal("a managed policy change must fence an already checked invocation")
	}
	manager.SetSDKFlagHooks(prepare(`null`))
	check("POLICY")
	writeClaudeSettingsTestFile(t, path, map[string]any{"hooks": managedHooks})
	check("LAUNCH", "POLICY")
	if err := manager.ValidateSDKFlagHooks(&ClaudeFlagHooks{definitions: make([]ClaudeCommand, 255)}); err == nil {
		t.Fatal("SDK update accepted too many hooks alongside existing policy")
	}
	check("LAUNCH", "POLICY")
}
