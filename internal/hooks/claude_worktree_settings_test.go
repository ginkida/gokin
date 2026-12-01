package hooks

import (
	"os"
	"path/filepath"
	"testing"

	"gokin/internal/claudesources"
)

func TestClaudeWorktreeBaseRefPrecedence(t *testing.T) {
	root := t.TempDir()
	work := filepath.Join(root, "work")
	user := filepath.Join(root, "user")
	managed := filepath.Join(root, "managed")
	put := func(path, contents string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	const head = `{"worktree":{"baseRef":"head"}}`
	const fresh = `{"worktree":{"baseRef":"fresh"}}`
	put(filepath.Join(user, "settings.json"), fresh)
	put(filepath.Join(work, ".claude", "settings.json"), head)
	put(filepath.Join(work, ".claude", "settings.local.json"), fresh)
	check := func(sources string, flag, want claudesources.WorktreeBaseRef) {
		t.Helper()
		selection, err := claudesources.Parse(sources)
		if err != nil {
			t.Fatal(err)
		}
		got, err := ReadClaudeWorktreeBaseRef(work, user, managed, selection, flag)
		if err != nil || got != want {
			t.Fatalf("sources %q flag %q: got %q, %v, want %q", sources, flag, got, err, want)
		}
	}
	check("user,project", "", "head")
	check("user,project,local", "", "fresh")
	check("user,project,local", "head", "head")
	check("", "", "fresh")
	put(filepath.Join(managed, "managed-settings.json"), head)
	check("user,project,local", "fresh", "head")
	put(filepath.Join(managed, "managed-settings.d", "30-worktree.json"), fresh)
	check("", "head", "fresh")
}

func TestClaudeWorktreeRetentionPrecedence(t *testing.T) {
	root := t.TempDir()
	work := filepath.Join(root, "work")
	user := filepath.Join(root, "user")
	managed := filepath.Join(root, "managed")
	put := func(dir, value string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(dir), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dir, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	check := func(sources string, flag *int, want int) {
		t.Helper()
		selection, err := claudesources.Parse(sources)
		if err != nil {
			t.Fatal(err)
		}
		got, err := ClaudeWorktreeRetentionDays(work, user, managed, selection, flag)
		if err != nil || got != want {
			t.Fatalf("retention=%d err=%v, want %d", got, err, want)
		}
	}
	check("", nil, 30)
	put(filepath.Join(user, "settings.json"), `{"cleanupPeriodDays":10}`)
	put(filepath.Join(work, ".claude", "settings.json"), `{"cleanupPeriodDays":20}`)
	put(filepath.Join(work, ".claude", "settings.local.json"), `{"cleanupPeriodDays":25}`)
	check("user,project", nil, 20)
	check("user,project,local", nil, 25)
	flag := 40
	check("user,project,local", &flag, 40)
	put(filepath.Join(managed, "managed-settings.json"), `{"cleanupPeriodDays":50}`)
	check("user,project,local", &flag, 50)
	put(filepath.Join(managed, "managed-settings.d", "60-retention.json"), `{"cleanupPeriodDays":0}`)
	if _, err := ClaudeWorktreeRetentionDays(work, user, managed, 0, &flag); err == nil {
		t.Fatal("invalid retention should suppress the sweep")
	}
}
