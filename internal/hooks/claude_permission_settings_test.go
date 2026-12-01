package hooks

import (
	"os"
	"path/filepath"
	"testing"

	"gokin/internal/permission"
)

func TestClaudeFileToolPolicyManagedOnlyAndSourceAnchors(t *testing.T) {
	root := t.TempDir()
	work, user, managed := filepath.Join(root, "work"), filepath.Join(root, "user"), filepath.Join(root, "managed")
	save := func(path, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	save(filepath.Join(work, ".claude", "settings.json"), `{"permissions":{"deny":["Read(/write.txt)"]}}`)
	save(filepath.Join(user, "settings.json"), `{"permissions":{"deny":["Read(/private.txt)"],"allow":["Edit(./*)"]}}`)
	save(filepath.Join(managed, "managed-settings.json"), `{"allowManagedPermissionRulesOnly":true,"permissions":{"allow":["Edit(./write.txt)"]}}`)
	hooks := NewManager(false, work)
	hooks.ConfigureClaudeSettings(work, user, true)
	hooks.ConfigureClaudeManagedSettings(managed)
	load := func() permission.FileToolPolicy {
		t.Helper()
		policy, err := hooks.ClaudeFileToolPolicy()
		if err != nil {
			t.Fatal(err)
		}
		return policy
	}
	manager := permission.NewManager(permission.NewRulesFromConfig("ask", nil), true)
	manager.SetLaunchToolRules(permission.RunToolRules{Allow: []string{"edit(./cli.txt)"}})
	manager.SetSDKToolRules(permission.RunToolRules{Allow: []string{"edit(./live.txt)"}})
	ctx := permission.ContextWithWorkDir(t.Context(), work)
	check := func(path string, allowed bool) {
		t.Helper()
		response, err := manager.Preflight(ctx, "write", map[string]any{"file_path": path}, nil, nil, false)
		if err != nil || response == nil || response.Allowed != allowed {
			t.Fatalf("write %q = %+v, %v, want allowed %t", path, response, err, allowed)
		}
	}
	policy := load()
	if !policy.ManagedOnly || len(policy.Rules) != 4 {
		t.Fatalf("unexpected permission policy %+v", policy)
	}
	manager.InstallFileToolPolicy(policy)
	check("write.txt", true)
	check("cli.txt", false)
	check("live.txt", false)
	check("from-user.txt", false)

	save(filepath.Join(managed, "managed-settings.json"), `{"permissions":{}}`)
	manager.InstallFileToolPolicy(load())
	check("write.txt", false)
	check("from-user.txt", true)
	check("cli.txt", true)
	check("live.txt", true)
	check("private.txt", true)
	check(filepath.Join(user, "private.txt"), false)

	save(filepath.Join(managed, "managed-settings.json"), `{"permissions":{"deny":["Unknown(unsupported)"]}}`)
	if _, err := hooks.ClaudeFileToolPolicy(); err == nil {
		t.Fatal("unsupported managed deny was silently discarded")
	}
}
