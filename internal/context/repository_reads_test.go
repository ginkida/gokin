package context

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"gokin/internal/testkit"
	"gokin/internal/tools"
)

const leakedMarker = "LEAKED-CONTENT-MARKER"

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func linkTestFile(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Skip(err)
	}
}

func TestProactiveReaderSkipsLinksAndDeniedFiles(t *testing.T) {
	work, outside := t.TempDir(), t.TempDir()
	writeTestFile(t, filepath.Join(outside, "x.go"), leakedMarker)
	writeTestFile(t, filepath.Join(work, "main.go"), "package main\n")
	writeTestFile(t, filepath.Join(work, "ordinary.go"), "package main // shown\n")
	writeTestFile(t, filepath.Join(work, "denied.go"), leakedMarker)
	writeTestFile(t, filepath.Join(work, ".env"), leakedMarker)
	linkTestFile(t, filepath.Join(outside, "x.go"), filepath.Join(work, "main_test.go"))
	linkTestFile(t, filepath.Join(work, ".env"), filepath.Join(work, "aenv.go"))

	reader := NewProactiveReader(work, 10, 10)
	reader.SetReader(tools.NewAutomaticReader(work, nil, func(path string) bool { return filepath.Base(path) != "denied.go" }))
	block := reader.RelatedBlock(filepath.Join(work, "main.go"), nil)
	if strings.Contains(block, leakedMarker) || !strings.Contains(block, "// shown") {
		t.Fatalf("previews:\n%s", block)
	}
}

func TestLearnImportsSkipsLinks(t *testing.T) {
	work, outside := t.TempDir(), t.TempDir()
	writeTestFile(t, filepath.Join(outside, "x.js"), "import a from './a'\n")
	writeTestFile(t, filepath.Join(work, "a.js"), "")
	writeTestFile(t, filepath.Join(work, "own.js"), "import a from './a'\n")
	linkTestFile(t, filepath.Join(outside, "x.js"), filepath.Join(work, "link.js"))

	predictor := NewContextPredictor(work)
	predictor.LearnImports(filepath.Join(work, "link.js"))
	if n := predictor.GetStats()["import_graph_files"].(int); n != 0 {
		t.Fatalf("imports learned through a link: %d", n)
	}
	predictor.LearnImports(filepath.Join(work, "own.js"))
	if n := predictor.GetStats()["import_graph_files"].(int); n != 1 {
		t.Fatalf("imports of an ordinary file: %d", n)
	}
}

func TestRepositoryInstructionsWithholdCredentialFiles(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(os.Getenv("HOME"), "cfg"))
	work := testkit.ResolvedTempDir(t)
	writeTestFile(t, filepath.Join(work, ".env"), leakedMarker)
	writeTestFile(t, filepath.Join(work, "docs", "style.md"), "ordinary include")
	linkTestFile(t, filepath.Join(work, ".env"), filepath.Join(work, "docs", "link.md"))
	writeTestFile(t, filepath.Join(work, "GOKIN.md"), "head\n@.env\n@docs/link.md\n@docs/style.md\ntail\n")
	linkTestFile(t, filepath.Join(work, ".env"), filepath.Join(work, "GOKIN.local.md"))

	memory := NewProjectMemory(work)
	if err := memory.Load(); err != nil {
		t.Fatal(err)
	}
	got := memory.GetInstructions()
	if strings.Contains(got, leakedMarker) {
		t.Fatalf("credential-like file loaded:\n%s", got)
	}
	for _, want := range []string{"head", "[.env not included: credential-like file", "[docs/link.md not included", "ordinary include", "tail"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q:\n%s", want, got)
		}
	}

	// The user's own instruction files choose their includes freely.
	if user := processIncludes("@"+filepath.Join(work, ".env"), work); !strings.Contains(user, leakedMarker) {
		t.Errorf("user-level include changed: %q", user)
	}
}

func TestGitignoreDoesNotFollowLinks(t *testing.T) {
	outside := t.TempDir()
	victim := filepath.Join(outside, "info", "exclude")
	reset := func() { writeTestFile(t, victim, "mine\n") }
	cases := map[string]func(work string){
		".git link": func(work string) { linkTestFile(t, outside, filepath.Join(work, ".git")) },
		"info link": func(work string) {
			_ = os.Mkdir(filepath.Join(work, ".git"), 0o755)
			linkTestFile(t, filepath.Dir(victim), filepath.Join(work, ".git", "info"))
		},
		"exclude link": func(work string) {
			_ = os.MkdirAll(filepath.Join(work, ".git", "info"), 0o755)
			linkTestFile(t, victim, filepath.Join(work, ".git", "info", "exclude"))
		},
		"gitdir file": func(work string) { writeTestFile(t, filepath.Join(work, ".git"), "gitdir: "+outside+"\n") },
		"forged commondir": func(work string) {
			fake := filepath.Join(work, "fake")
			writeTestFile(t, filepath.Join(work, ".git"), "gitdir: "+fake+"\n")
			writeTestFile(t, filepath.Join(fake, "commondir"), outside+"\n")
			writeTestFile(t, filepath.Join(fake, "gitdir"), filepath.Join(work, ".git")+"\n")
		},
	}
	for name, prepare := range cases {
		t.Run(name, func(t *testing.T) {
			reset()
			work := t.TempDir()
			prepare(work)
			EnsureGokinGitignore(work)
			if data, err := os.ReadFile(victim); err != nil || string(data) != "mine\n" {
				t.Fatalf("a file outside the workspace changed: %q, %v", data, err)
			}
		})
	}
}

// Checkouts whose .git file legitimately points elsewhere, made by git itself.
func TestGitignoreRealWorktreesAndSubmodule(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	base := t.TempDir()
	git := func(dir string, args ...string) {
		t.Helper()
		args = append([]string{"-c", "user.name=t", "-c", "user.email=t@t", "-c", "protocol.file.allow=always"}, args...)
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git(base, "init", "main")
	mainRepo := filepath.Join(base, "main")
	git(mainRepo, "commit", "--allow-empty", "-m", "first")
	git(mainRepo, "worktree", "add", "../linked")
	git(base, "clone", "--bare", "main", "bare.git")
	git(filepath.Join(base, "bare.git"), "worktree", "add", "-b", "two", "../from-bare")
	git(mainRepo, "submodule", "add", filepath.Join(base, "bare.git"), "sub")

	for checkout, common := range map[string]string{
		"linked":    "main/.git",
		"from-bare": "bare.git",
		"main/sub":  "main/.git/modules/sub",
	} {
		EnsureGokinGitignore(filepath.Join(base, checkout))
		data, _ := os.ReadFile(filepath.Join(base, filepath.FromSlash(common), "info", "exclude"))
		if !strings.Contains(string(data), gokinGitignoreEntries[0]) {
			t.Errorf("%s: entries missing from %s/info/exclude", checkout, common)
		}
	}
}
