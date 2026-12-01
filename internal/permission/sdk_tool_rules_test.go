package permission

import "testing"

func TestSDKToolRulesKeepLaunchAndScopedAuthority(t *testing.T) {
	manager := NewManager(DefaultRules(), true)
	manager.SetSDKMode("bypassPermissions")
	manager.SetLaunchToolRules(RunToolRules{
		Ask:  []string{"edit(./ask-always.txt)"},
		Deny: []string{"edit(./blocked.txt)"},
	})
	scoped := manager.WithPolicyOverrides(map[string]Level{"write": LevelAllow})
	workDir := t.TempDir()
	ctx := ContextWithWorkDir(t.Context(), workDir)
	check := func(name string, allowed bool) {
		t.Helper()
		result, err := scoped.Preflight(ctx, "write", map[string]any{"file_path": name}, []string{"write"}, nil, false)
		if err != nil || result.Allowed != allowed {
			t.Fatalf("preflight %s = %+v, %v; allowed=%t", name, result, err, allowed)
		}
	}

	check("live.txt", true)
	fence := scoped.SDKModeFence()
	manager.SetSDKToolRules(RunToolRules{
		Allow: []string{"write"},
		Ask:   []string{"edit(./live.txt)", "edit(./blocked.txt)"},
	})
	if fence() {
		t.Fatal("older execution authority survived a live permission update")
	}
	check("live.txt", false)
	check("ask-always.txt", false)
	check("blocked.txt", false)
	promptable, err := scoped.Preflight(ctx, "write", map[string]any{"file_path": "live.txt"}, nil, nil, true)
	if err != nil || !promptable.Allowed {
		t.Fatalf("ask should remain eligible for the approval channel: %+v, %v", promptable, err)
	}
	denied, err := scoped.Preflight(ctx, "write", map[string]any{"file_path": "blocked.txt"}, nil, nil, true)
	if err != nil || denied.Allowed {
		t.Fatalf("launch deny must win even with an approval channel: %+v, %v", denied, err)
	}

	fence = scoped.SDKModeFence()
	manager.SetSDKToolRules(RunToolRules{
		Allow: []string{"write"},
		Ask:   []string{"edit(./live.txt)", "edit(./blocked.txt)"},
	})
	if !fence() {
		t.Fatal("an unchanged effective rule set invalidated authority")
	}
	manager.SetSDKToolRules(RunToolRules{})
	check("live.txt", true)
	check("ask-always.txt", false)
	check("blocked.txt", false)
}
