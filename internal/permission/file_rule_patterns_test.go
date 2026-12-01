package permission

import (
	"os"
	"path/filepath"
	"testing"
)

func TestFileRuleExceptionsStayInOrderAndInTheirSource(t *testing.T) {
	root := t.TempDir()
	makeRule := func(raw, file string) FileToolRule {
		t.Helper()
		rule, err := NewFileToolRule(LevelDeny, "localSettings", raw, root, file)
		if err != nil {
			t.Fatal(err)
		}
		return rule
	}
	check := func(policy FileToolPolicy, tool, target string, want bool) {
		t.Helper()
		got := policy.matches(t.Context(), LevelDeny, tool, map[string]any{"file_path": target}, root)
		if got != want {
			t.Fatalf("%s %q restricted = %t, want %t", tool, target, got, want)
		}
	}
	base := FileToolPolicy{Rules: []FileToolRule{
		makeRule("Read(!early.tmp)", "first"),
		makeRule("Read(*.tmp)", "first"),
		makeRule("Read(!sample.tmp)", "first"),
		makeRule("Read(!directory-exception.tmp/)", "first"),
		makeRule("Read(!other.tmp)", "second"),
		makeRule("Read(/anchored.tmp)", "first"),
		makeRule("Read(!anchored.tmp)", "first"),
		makeRule("Read(secrets/**)", "first"),
		makeRule("Read(!secrets/public/**)", "first"),
	}}
	check(base, "read", "nested/sample.tmp", false)
	check(base, "write", "nested/sample.tmp", false)
	check(base, "read", "nested/other.tmp", true)
	check(base, "read", "early.tmp", true)
	check(base, "read", "directory-exception.tmp", true)
	check(base, "read", "anchored.tmp", true)
	check(base, "read", "secrets/public/info.txt", true)
	if !base.matches(t.Context(), LevelDeny, "copy", map[string]any{
		"source": "nested/sample.tmp", "destination": "nested/other.tmp",
	}, root) {
		t.Fatal("exception for the source also released the restricted destination")
	}

	if err := os.WriteFile(filepath.Join(root, "private.tmp"), []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("private.tmp", filepath.Join(root, "sample.tmp")); err == nil {
		check(base, "read", "sample.tmp", true)
	}
	base.Rules = append(base.Rules, makeRule("Read(sample.tmp)", "first"))
	check(base, "read", "nested/sample.tmp", true)
}
