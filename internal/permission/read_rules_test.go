package permission

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"gokin/internal/testkit"
)

func foldForTest(t *testing.T, fold bool) {
	t.Helper()
	previous := foldPermissionPaths
	foldPermissionPaths = fold
	t.Cleanup(func() { foldPermissionPaths = previous })
}

func settingsRules(t *testing.T, behavior Level, anchor string, raw ...string) FileToolPolicy {
	t.Helper()
	var policy FileToolPolicy
	for _, text := range raw {
		rule, err := NewFileToolRule(behavior, "projectSettings", text, anchor, filepath.Join(anchor, ".claude", "settings.json"))
		if err != nil {
			t.Fatal(err)
		}
		policy.Rules = append(policy.Rules, rule)
	}
	return policy
}

func TestDenyAndAskPathRulesIgnoreCaseOfTheDisk(t *testing.T) {
	work := testkit.ResolvedTempDir(t)
	ctx := ContextWithWorkDir(context.Background(), work)
	spellings := []string{
		"private/plan.txt", "Private/PLAN.txt", "\u212aeep/plan.txt",
		filepath.Join(work, "PRIVATE", "plan.txt"),
	}
	for _, fold := range []bool{true, false} {
		foldForTest(t, fold)
		for name, configure := range map[string]func(*Manager){
			"run deny": func(m *Manager) { m.SetRunToolRules(nil, []string{"read(./private/**)", "read(./keep/**)"}) },
			"run ask": func(m *Manager) {
				m.SetLaunchToolRules(RunToolRules{Ask: []string{"read(./private/**)", "read(./keep/**)"}})
			},
			"settings deny": func(m *Manager) {
				m.InstallFileToolPolicy(settingsRules(t, LevelDeny, work, "Read(private/)", "Read(keep/)"))
			},
			"settings ask": func(m *Manager) {
				m.InstallFileToolPolicy(settingsRules(t, LevelAsk, work, "Read(private/)", "Read(keep/)"))
			},
			"settings anchor": func(m *Manager) {
				m.InstallFileToolPolicy(settingsRules(t, LevelDeny, work, "Read(/private/**)", "Read(/keep/**)"))
			},
			"rule in capitals": func(m *Manager) { m.SetRunToolRules(nil, []string{"read(./PRIVATE/**)", "read(./KEEP/**)"}) },
		} {
			m := NewManager(nil, true)
			configure(m)
			for i, path := range spellings {
				exact := i == 0
				if name == "rule in capitals" {
					exact = i == 3
				}
				response, _ := m.Check(ctx, "read", map[string]any{"file_path": path})
				if response.Allowed == (fold || exact) {
					t.Errorf("fold=%v %s %q: %+v", fold, name, path, response)
				}
			}
			if response, _ := m.Check(ctx, "read", map[string]any{"file_path": "public/plan.txt"}); !response.Allowed {
				t.Errorf("fold=%v %s: ordinary file withheld: %+v", fold, name, response)
			}
			// A listing of the parent would reveal the directory just the same.
			if response, _ := m.Check(ctx, "grep", map[string]any{"path": "PRIVATE", "pattern": "x"}); fold && response.Allowed {
				t.Errorf("%s: directory search allowed: %+v", name, response)
			}
		}
	}
}

func TestAllowPathRulesStayExact(t *testing.T) {
	foldForTest(t, true)
	work := testkit.ResolvedTempDir(t)
	ctx := ContextWithWorkDir(context.Background(), work)
	m := NewManager(nil, true)
	m.SetRunToolRules([]string{"write(./out/**)"}, nil)
	if response, _ := m.Check(ctx, "write", map[string]any{"file_path": "out/a"}); !response.Allowed {
		t.Fatalf("exact allow: %+v", response)
	}
	if response, _ := m.Check(ctx, "write", map[string]any{"file_path": "OUT/a"}); response.Allowed {
		t.Fatal("an allow rule matched another spelling")
	}
	m = NewManager(nil, true)
	m.InstallFileToolPolicy(settingsRules(t, LevelDeny, work, "Read(private/*)", "Read(!private/open)"))
	if response, _ := m.Check(ctx, "read", map[string]any{"file_path": "private/open"}); !response.Allowed {
		t.Fatalf("exact exclusion: %+v", response)
	}
	if response, _ := m.Check(ctx, "read", map[string]any{"file_path": "private/OPEN"}); response.Allowed {
		t.Fatal("an exclusion matched another spelling")
	}
}

func TestReadDenyCoversGitToolsWithAFile(t *testing.T) {
	work := testkit.ResolvedTempDir(t)
	ctx := ContextWithWorkDir(context.Background(), work)
	for name, configure := range map[string]func(*Manager){
		"run":      func(m *Manager) { m.SetRunToolRules(nil, []string{"read(./private/**)"}) },
		"settings": func(m *Manager) { m.InstallFileToolPolicy(settingsRules(t, LevelDeny, work, "Read(private/)")) },
	} {
		m := NewManager(nil, true)
		configure(m)
		for _, tool := range []string{"git_diff", "git_log", "review_changes"} {
			for path, allowed := range map[string]bool{"private/a": false, "private": false, "public/a": true, "": true} {
				args := map[string]any{}
				if path != "" {
					args["file"] = path
				}
				if response, _ := m.Check(ctx, tool, args); response.Allowed != allowed {
					t.Errorf("%s: %s %q: %+v", name, tool, path, response)
				}
			}
		}
	}
}

func TestReadDeniedAnswersForEachFile(t *testing.T) {
	work := testkit.ResolvedTempDir(t)
	if err := os.MkdirAll(filepath.Join(work, "private"), 0700); err != nil {
		t.Fatal(err)
	}
	if ReadDenied(context.Background(), "private/a") {
		t.Fatal("denied without a policy")
	}
	check := func(name string, ctx context.Context, want map[string]bool) {
		t.Helper()
		for path, denied := range want {
			if ReadDenied(ctx, path) != denied {
				t.Errorf("%s: %q denied=%v", name, path, !denied)
			}
		}
	}
	want := map[string]bool{"private/a": true, filepath.Join(work, "private", "a"): true, "public/a": false, ".env": false}
	m := NewManager(nil, true)
	m.SetPromptHandler(func(context.Context, *Request) (Decision, error) { t.Error("prompted"); return DecisionAllow, nil })
	ctx := ContextWithReadRules(context.Background(), m, nil, work)
	check("no rules", ctx, map[string]bool{"private/a": false})
	m.SetRunToolRules(nil, []string{"read(./private/**)"})
	check("run", ctx, want)
	check("scoped manager", ContextWithReadRules(context.Background(), m.WithPolicyOverrides(map[string]Level{"git_diff": LevelAllow}), nil, work), want)
	m.SetEnabled(false)
	check("bypass", ctx, want)
	m = NewManager(nil, true)
	m.InstallFileToolPolicy(settingsRules(t, LevelDeny, work, "Read(private/)"))
	check("settings", ContextWithReadRules(context.Background(), m, nil, work), want)
	check("skill", ContextWithReadRules(context.Background(), nil, func() []string { return []string{"read(./private/**)"} }, work), want)
	m = NewManager(NewRulesFromConfig("allow", map[string]string{"read": "deny"}), true)
	check("tool policy", ContextWithReadRules(context.Background(), m, nil, work), map[string]bool{"public/a": true})
}
