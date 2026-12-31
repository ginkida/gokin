package permission

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestLiteralBashChainPreservesArgumentsAndReportsOutput(t *testing.T) {
	var segments []string
	var got []string
	var writes []bool
	cmd := "cd 'каталог 1' && go test -run '^Test(A|B)$' ./... > 'test results'"
	ok := IsLiteralBashChain(cmd, func(segment string, _, args []string, redirected bool) bool {
		segments = append(segments, segment)
		got = append(got, args...)
		writes = append(writes, redirected)
		return true
	})
	if !ok || !slices.Equal(segments, []string{"cd 'каталог 1'", "go test -run '^Test(A|B)$' ./..."}) ||
		!slices.Equal(got, []string{"cd", "каталог 1", "go", "test", "-run", "^Test(A|B)$", "./..."}) ||
		!slices.Equal(writes, []bool{false, true}) {
		t.Fatalf("ok=%v, segments=%q, words=%q, output=%v", ok, segments, got, writes)
	}
	for _, cmd := range []string{
		"", "go test &&", "(go test)", "! go test", "go test &", "go test ;", "go test || true",
		"env=$local go test", "env+=local go test", "env=(a b) go test", "env=local", "go test >&file", "go test 2>&-", "go test $pkg", "go test > $file", "go test < file", "go test | cat",
		"go test\ntrue", "go test\x00", "go test\xff", strings.Repeat("x", 65537),
	} {
		if IsLiteralBashChain(cmd, func(string, []string, []string, bool) bool { return true }) {
			t.Errorf("incorrectly recognized %q", cmd[:min(len(cmd), 50)])
		}
	}
}

func TestBashFileRulesUseShellScopeAndKeepBashApprovalSeparate(t *testing.T) {
	root := t.TempDir()
	source, cwd := filepath.Join(root, "settings.json"), filepath.Join(root, "nested")
	makeRule := func(level Level, raw string) FileToolRule {
		t.Helper()
		rule, err := NewFileToolRule(level, "projectSettings", raw, root, source)
		if err != nil {
			t.Fatal(err)
		}
		return rule
	}
	manager := NewManager(NewRulesFromConfig("ask", nil), true)
	manager.InstallFileToolPolicy(FileToolPolicy{Rules: []FileToolRule{
		makeRule(LevelDeny, "Read(/nested/private/**)"),
		makeRule(LevelDeny, "Edit(/nested/output/**)"),
		makeRule(LevelAsk, "Read(/nested/review.txt)"),
		makeRule(LevelAllow, "Read(/nested/visible.txt)"),
	}})
	ctx := ContextWithWorkDir(t.Context(), root)
	cases := []struct {
		command string
		allowed bool
	}{
		{`cat "private/my fixture.txt"`, false},
		{`head -n 1 "private/my fixture.txt"`, false},
		{`tail --lines=1 "private/my fixture.txt"`, false},
		{`sed -n '1p' "private/my fixture.txt"`, false},
		{`wc -l "private/my fixture.txt"`, false},
		{`cat < "private/my fixture.txt"`, false},
		{`cat visible.txt | tee "output/new.txt"`, false},
		{`printf fixture > "output/new.txt"`, false},
		{`sed -i -e 's/before/after/' "output/new.txt"`, false},
		{`cd private && printf fixture && cat 'my fixture.txt'`, false},
		{`cat review.txt`, false},
		{`cat visible.txt`, true},
	}
	check := func(command string, allowed bool) {
		t.Helper()
		args := map[string]any{"command": command, ExecutionScopeArg: map[string]any{"cwd": cwd}}
		result, err := manager.Preflight(ctx, "bash", args, nil, nil, false)
		if err != nil || result == nil || result.Allowed != allowed {
			t.Fatalf("%q: got %+v (%v), want allowed %t", command, result, err, allowed)
		}
	}
	check("cat visible.txt", false)
	manager.SetLaunchToolRules(RunToolRules{Allow: []string{"bash"}})
	for _, tt := range cases {
		check(tt.command, tt.allowed)
	}
	manager.SetLaunchToolRules(RunToolRules{Allow: []string{"bash"}, Deny: []string{"read(./nested/cli.txt)"}})
	check("cat cli.txt", false)
	manager.SetSDKMode("bypassPermissions")
	check("cat cli.txt", false)
	check(`cat "private/my fixture.txt"`, false)
}
