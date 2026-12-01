package permission

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestRemoveFileToolAllowsKeepsOtherSourcesAndDenies(t *testing.T) {
	root := t.TempDir()
	const raw = `Read(/draft \[1\].txt)`
	var policy FileToolPolicy
	for _, entry := range []struct {
		behavior Level
		source   string
	}{{LevelAllow, "session"}, {LevelAllow, "localSettings"}, {LevelDeny, "session"}} {
		rule, err := NewFileToolRule(entry.behavior, entry.source, raw, root, "")
		if err != nil {
			t.Fatal(err)
		}
		policy.Rules = append(policy.Rules, rule)
	}
	manager := NewManager(nil, true)
	manager.InstallFileToolPolicy(policy)
	fence := manager.SDKModeFence()
	manager.RemoveFileToolAllows("session", []string{raw})
	remaining := manager.FileToolPolicySnapshot().Rules
	if fence() || len(remaining) != 2 || remaining[0] != policy.Rules[1] || remaining[1] != policy.Rules[2] {
		t.Fatalf("incorrect removal: current=%t rules=%+v", fence(), remaining)
	}
	fence = manager.SDKModeFence()
	manager.RemoveFileToolAllows("session", []string{raw})
	if !fence() {
		t.Fatal("idempotent removal changed policy authority")
	}
}

func TestSDKFileApprovalEscapesPathAndDoesNotFollowNewAlias(t *testing.T) {
	root := t.TempDir()
	name, pattern, ok := SDKFileApprovalRule("write", "draft [1] (v2).txt", root)
	if !ok || name != "Edit" || pattern != `/draft \[1\] \(v2\).txt` {
		t.Fatalf("unexpected approval %q %q (%t)", name, pattern, ok)
	}
	entry, err := NewFileToolRule(LevelAllow, "localSettings", name+"("+pattern+")", root, "")
	if err != nil {
		t.Fatal(err)
	}
	policy := FileToolPolicy{Rules: []FileToolRule{entry}}
	check := func(target string, want bool) {
		t.Helper()
		if got := policy.matches(t.Context(), LevelAllow, "edit", map[string]any{"file_path": target}, root); got != want {
			t.Fatalf("approval for %q = %t, want %t", target, got, want)
		}
	}
	check("draft [1] (v2).txt", true)
	check("draft 1 (v2).txt", false)
	if policy.matches(t.Context(), LevelAllow, "delete", map[string]any{"path": "draft [1] (v2).txt"}, root) {
		t.Fatal("a saved edit also allowed deletion")
	}
	if err := os.WriteFile(filepath.Join(root, "other.txt"), []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("other.txt", filepath.Join(root, "draft [1] (v2).txt")); err != nil {
		t.Skipf("symlinks: %v", err)
	}
	check("draft [1] (v2).txt", false)
	if _, _, ok := SDKFileApprovalRule("read", "draft [1] (v2).txt", root); ok {
		t.Fatal("offered an approval for a symlink")
	}
}

func TestScopedFileAllowsRejectPaddedTargets(t *testing.T) {
	root := t.TempDir()
	name, pattern, ok := SDKFileApprovalRule("write", "approved.txt", root)
	if !ok {
		t.Fatal("fixture did not qualify for a file approval")
	}
	raw := name + "(" + pattern + ")"
	saved, err := NewFileToolRule(LevelAllow, "session", raw, root, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, source := range []string{"saved", "launch", "skill"} {
		t.Run(source, func(t *testing.T) {
			manager := NewManager(DefaultRules(), true)
			manager.SetDontAsk(true)
			var grants []string
			switch source {
			case "saved":
				if err := manager.AddApprovedFileToolRule(saved); err != nil {
					t.Fatal(err)
				}
			case "launch":
				manager.SetRunToolRules([]string{saved.canonical}, nil)
			case "skill":
				grants = []string{saved.canonical}
			}
			ctx := ContextWithWorkDir(t.Context(), root)
			for _, path := range []string{"approved.txt", " approved.txt", "approved.txt ", "\tapproved.txt", "other.txt"} {
				args := map[string]any{"file_path": path}
				response, err := manager.CheckWithTemporaryToolRules(ctx, "write", args, grants, nil)
				if err != nil || response.Allowed != (path == "approved.txt") {
					t.Errorf("write %q: response=%+v err=%v", path, response, err)
				}
			}
		})
	}
	manager := NewManager(DefaultRules(), true)
	manager.SetDontAsk(true)
	ctx := ContextWithWorkDir(t.Context(), root)
	manager.SetRunToolRules([]string{"edit(/src/**)"}, []string{"edit(/approved.txt)"})
	response, err := manager.Check(ctx, "copy", map[string]any{"source": "src/from", "destination": " src/to"})
	if err != nil || response.Allowed {
		t.Errorf("copy: response=%+v err=%v", response, err)
	}
	manager.SetRunToolRules([]string{"edit"}, []string{"edit(/approved.txt)"})
	response, err = manager.Check(ctx, "write", map[string]any{"file_path": " approved.txt "})
	if err != nil || response.Allowed {
		t.Fatalf("padded target escaped a deny: response=%+v err=%v", response, err)
	}
}

func TestClearSessionRevokesSDKFileAllows(t *testing.T) {
	root := t.TempDir()
	manager := NewManager(DefaultRules(), true)
	manager.SetDontAsk(true)
	ctx := ContextWithWorkDir(t.Context(), root)
	var persistent []FileToolRule
	for _, fixture := range []struct {
		behavior Level
		source   string
		raw      string
	}{
		{LevelAllow, "localSettings", "Edit(/local.txt)"},
		{LevelAllow, "policySettings", "Edit(/managed.txt)"},
		{LevelDeny, "session", "Edit(/protected.txt)"},
	} {
		rule, err := NewFileToolRule(fixture.behavior, fixture.source, fixture.raw, root, "")
		if err != nil {
			t.Fatal(err)
		}
		persistent = append(persistent, rule)
	}
	manager.InstallFileToolPolicy(FileToolPolicy{Rules: persistent})
	session, err := NewFileToolRule(LevelAllow, "session", "Edit(/session.txt)", root, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.AddApprovedFileToolRule(session); err != nil {
		t.Fatal(err)
	}
	scoped := manager.WithPolicyOverrides(nil)
	check := func(m *Manager, path string, allowed bool) {
		t.Helper()
		response, err := m.Check(ctx, "write", map[string]any{"file_path": path})
		if err != nil || response.Allowed != allowed {
			t.Errorf("write %q: response=%+v err=%v", path, response, err)
		}
	}
	check(manager, "session.txt", true)
	check(scoped, "session.txt", true)
	fence := scoped.SDKModeFence()
	manager.ClearSession()
	check(manager, "session.txt", false)
	check(scoped, "session.txt", false)
	check(manager, "local.txt", true)
	check(manager, "managed.txt", true)
	check(manager, "protected.txt", false)
	if fence() || !slices.Equal(manager.FileToolPolicySnapshot().Rules, persistent) {
		t.Fatalf("clear left stale authority or changed persistent policy: current=%t rules=%+v", fence(), manager.FileToolPolicySnapshot().Rules)
	}
	fence = manager.SDKModeFence()
	manager.ClearSession()
	if fence() {
		t.Fatal("clear left pending SDK approvals current with an empty grant list")
	}
}
