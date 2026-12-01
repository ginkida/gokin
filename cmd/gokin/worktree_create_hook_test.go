package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"gokin/internal/claudesources"
	"gokin/internal/config"
	"gokin/internal/hooks"
	"gokin/internal/testkit"
)

func TestForegroundWorktreeCreateHookPolicyAndPaths(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses Unix shell and symbolic links")
	}
	root := testkit.ResolvedTempDir(t)
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(root, "user"))
	t.Setenv("GOKIN_NO_PLUGINS", "1")
	launch := filepath.Join(root, "project")
	target := filepath.Join(root, "checkout spaces")
	for _, dir := range []string{filepath.Join(launch, ".claude"), target} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(target, filepath.Join(launch, "redirect")); err != nil {
		t.Fatal(err)
	}
	flagLayer := func(command string) json.RawMessage {
		t.Helper()
		data, err := json.Marshal(map[string]any{"WorktreeCreate": []any{map[string]any{"matcher": "^never$", "hooks": []any{
			map[string]any{"type": "command", "command": command},
		}}}})
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	projectSettings, err := json.Marshal(map[string]any{"hooks": flagLayer("touch project-executed; printf '../checkout spaces\\n'")})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(launch, ".claude", "settings.json"), projectSettings, 0600); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Hooks: config.HooksConfig{Enabled: true}}
	ctx := hooks.ContextWithRuntimeInfo(t.Context(), hooks.RuntimeInfo{SessionID: "fixture-id"})
	run := func(command string) (string, bool, error) {
		t.Helper()
		flags := claudesources.FlagSettings{}
		if command != "" {
			flags.Hooks = flagLayer(command)
		}
		prepared, err := hooks.PrepareClaudeFlagHooks(flags.Hooks)
		if err != nil {
			t.Fatal(err)
		}
		return launchWorktreeWithHooks(ctx, launch, "feature/one", 0, flags, prepared, cfg, false, false)
	}
	got, custom, err := run("cat > hook-input; printf 'banner\\n\\033[32m../checkout spaces\\033[0m\\n'; printf 'stderr\\n' >&2")
	if err != nil || !custom || got != target {
		t.Fatalf("custom worktree = %q, %t, %v", got, custom, err)
	}
	payload, err := os.ReadFile(filepath.Join(launch, "hook-input"))
	if err != nil {
		t.Fatal(err)
	}
	var input map[string]string
	if err := json.Unmarshal(payload, &input); err != nil || input["name"] != "feature/one" || input["cwd"] != launch ||
		input["session_id"] != "fixture-id" || input["hook_event_name"] != "WorktreeCreate" {
		t.Fatalf("hook input %s: %v", payload, err)
	}
	marker := filepath.Join(launch, "project-executed")
	if _, err := os.Lstat(marker); !os.IsNotExist(err) {
		t.Fatalf("untrusted project hook ran: %v", err)
	}
	for _, command := range []string{"exit 1", "printf '  '", "printf '.\\n'", "printf 'redirect\\n'", "printf '%s/.\\n' \"$PWD\""} {
		if path, custom, err := run(command); err == nil || custom || path != "" {
			t.Errorf("%q accepted: %q, %t, %v", command, path, custom, err)
		}
	}
	cfg.Hooks.TrustedWorkspaces = []string{launch}
	if got, custom, err := run(""); err != nil || !custom || got != target {
		t.Fatalf("trusted project worktree = %q, %t, %v", got, custom, err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatal(err)
	}
	git := exec.CommandContext(t.Context(), "git", "init", "-q", launch)
	if output, err := git.CombinedOutput(); err != nil {
		t.Fatalf("initialize Git checkout: %v\n%s", err, output)
	}
	if err := os.Mkdir(filepath.Join(launch, "source"), 0700); err != nil {
		t.Fatal(err)
	}
	cfg.Hooks.TrustedWorkspaces = nil
	if path, custom, err := run("printf 'source\\n'"); err == nil || custom || path != "" {
		t.Errorf("source subdirectory accepted: %q, %t, %v", path, custom, err)
	}
}
