package skills

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"gokin/internal/claudesources"
	"gokin/internal/testkit"
)

func TestWorktreeProjectSkillsAndCommandsReloadIndependently(t *testing.T) {
	base := testkit.ResolvedTempDir(t)
	checkout := filepath.Join(testkit.ResolvedTempDir(t), "linked")
	git := func(args ...string) {
		t.Helper()
		if out, err := exec.Command("git", append([]string{"-C", base}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s %v", args, out, err)
		}
	}
	git("init", "-qb", "main")
	git("-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "--allow-empty", "-qm", "base")
	git("worktree", "add", "--detach", checkout)
	writeCommandTestFile(t, filepath.Join(base, ".claude", "commands"), "main-command.md", "Main command")
	writeCommandTestFile(t, filepath.Join(base, ".claude", "skills", "main-skill"), "SKILL.md", "---\nname: main-skill\ndescription: Main skill\n---\nMain instructions")
	selection, err := claudesources.Parse("project")
	if err != nil {
		t.Fatal(err)
	}
	catalog := NewCatalogWithClaudeSources(DefaultRootsWithClaudeSources(checkout, selection), selection)
	check := func(name string, exists bool) {
		t.Helper()
		if _, found := catalog.Get(name); found != exists {
			t.Fatalf("skill %s found=%v, want %v", name, found, exists)
		}
	}
	check("main-skill", true)
	check("main-command", true)
	localSkills := filepath.Join(checkout, ".claude", "skills")
	if err := os.MkdirAll(localSkills, 0700); err != nil {
		t.Fatal(err)
	}
	catalog.ReloadIfChanged()
	check("main-skill", false)
	check("main-command", true)
	if err := os.Remove(localSkills); err != nil {
		t.Fatal(err)
	}
	writeCommandTestFile(t, filepath.Join(checkout, ".claude", "commands"), "local-command.md", "Local command")
	catalog.ReloadIfChanged()
	check("main-skill", true)
	check("main-command", false)
	check("local-command", true)
}
