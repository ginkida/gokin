package agent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"gokin/internal/hooks"
	"gokin/internal/testkit"
	"gokin/internal/tools"
)

func TestExplicitAgentWorktreeCreateHookReplacesGitAndRetainsCheckout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses Unix shell hooks")
	}
	parent := testkit.ResolvedTempDir(t)
	launch, childPath := filepath.Join(parent, "launch"), filepath.Join(parent, "hook checkout")
	if err := os.MkdirAll(filepath.Join(launch, ".claude"), 0700); err != nil {
		t.Fatal(err)
	}
	configure := func(command string) *hooks.Manager {
		t.Helper()
		settings, err := json.Marshal(map[string]any{"hooks": map[string]any{
			"WorktreeCreate": []any{map[string]any{"matcher": "ignored", "hooks": []any{
				map[string]any{"type": "command", "command": command},
			}}},
		}})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(launch, ".claude", "settings.json"), settings, 0600); err != nil {
			t.Fatal(err)
		}
		manager := hooks.NewManager(true, launch)
		manager.ConfigureClaudeSettings(launch, "", true)
		return manager
	}
	registry := tools.NewRegistry()
	runner := NewRunner(t.Context(), nil, registry, launch)
	types := NewAgentTypeRegistry()
	definitions, err := DecodeClaudeSessionAgents([]byte(`{"fixture":{"description":"Fixture","prompt":"Run","tools":[],"isolation":"worktree"}}`))
	if err != nil {
		t.Fatal(err)
	}
	types.SetClaudeSessionAgents(definitions, false)
	runner.SetTypeRegistry(types)
	runner.SetHooks(configure(`mkdir '../hook checkout' && cat > hook-input.json && printf 'startup banner\n\033[32m../hook checkout\033[0m\n' && printf 'diagnostic\n' >&2`))
	child := runner.newConfiguredAgent(t.Context(), runner.snapshotAgentDeps(), "fixture", 2, "", nil)
	if child.definitionError != nil || child.workDir != childPath {
		t.Fatalf("created cwd=%q err=%v", child.workDir, child.definitionError)
	}
	payload, err := os.ReadFile(filepath.Join(launch, "hook-input.json"))
	if err != nil {
		t.Fatal(err)
	}
	var input map[string]string
	if err := json.Unmarshal(payload, &input); err != nil || input["name"] == "" || input["cwd"] != launch || input["hook_event_name"] != "WorktreeCreate" {
		t.Fatalf("unexpected hook input: %s %v", payload, err)
	}
	result := &AgentResult{Status: AgentStatusCompleted, Completed: true}
	if err := runner.finalizeAgentWorkspace(child, result); err != nil || result.Metadata["isolated_workspace_dir"] != childPath {
		t.Fatalf("hook checkout was not retained: %+v %v", result.Metadata, err)
	}
	restored := runner.newRestoredAgent(t.Context(), runner.snapshotAgentDeps(), child.GetState(), nil)
	if restored.definitionError != nil || restored.workDir != childPath {
		t.Fatalf("resume did not reuse custom checkout: cwd=%q err=%v", restored.workDir, restored.definitionError)
	}

	if err := os.Symlink(parent, filepath.Join(launch, "alias")); err != nil {
		t.Fatal(err)
	}
	runner.SetHooks(configure(`printf 'alias/hook checkout\n'`))
	throughAlias := runner.newConfiguredAgent(t.Context(), runner.snapshotAgentDeps(), "fixture", 2, "", nil)
	if throughAlias.definitionError != nil || throughAlias.workDir != childPath {
		t.Fatalf("symlinked ancestor: cwd=%q err=%v", throughAlias.workDir, throughAlias.definitionError)
	}

	for _, command := range []string{"exit 1", "printf '  '", "printf '.\\n'", "printf '../missing\\n'", "printf 'alias/launch\\n'"} {
		runner.SetHooks(configure(command))
		bad := runner.newConfiguredAgent(t.Context(), runner.snapshotAgentDeps(), "fixture", 2, "", nil)
		if bad.definitionError == nil || bad.isolatedWorkspace != nil {
			t.Fatalf("bad hook %q was accepted: %v", command, bad.definitionError)
		}
	}
}
