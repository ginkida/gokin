package tools

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"gokin/internal/permission"
	"gokin/internal/security"
)

const leakedMarker = "LEAKED-CONTENT-MARKER"

func writeTestFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func linkTestFile(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Skip(err)
	}
}

func runTestGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func executeTool(t *testing.T, tool Tool, args map[string]any) ToolResult {
	t.Helper()
	result, err := tool.Execute(context.Background(), args)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func resultText(r ToolResult) string { return r.Content + "\n" + r.Error }

func TestAutomaticReaderScope(t *testing.T) {
	work, outside := resolvedTempDir(t), resolvedTempDir(t)
	writeTestFiles(t, outside, map[string]string{"secret.go": leakedMarker, "granted.go": "package granted\n"})
	writeTestFiles(t, work, map[string]string{"a.go": "package a\n", "denied.go": "package a\n", ".env": leakedMarker})
	linkTestFile(t, filepath.Join(outside, "secret.go"), filepath.Join(work, "out.go"))
	linkTestFile(t, filepath.Join(work, ".env"), filepath.Join(work, "env.go"))

	var grants []string
	reader := NewAutomaticReader(work, func() []string { return grants }, func(path string) bool { return filepath.Base(path) != "denied.go" })
	for _, name := range []string{"out.go", "env.go", ".env", "denied.go", ".", "missing.go", "../" + filepath.Base(outside) + "/secret.go"} {
		if data, ok := reader.Read(filepath.Join(work, name), 1<<10); ok {
			t.Errorf("%s was read automatically: %q", name, data)
		}
	}
	if data, ok := reader.Read(filepath.Join(work, "a.go"), 4); !ok || string(data) != "pack" {
		t.Errorf("bounded read of an ordinary file = %q, %v", data, ok)
	}
	granted := filepath.Join(outside, "granted.go")
	if _, ok := reader.Read(granted, 1<<10); ok {
		t.Error("a directory that was not granted must stay out")
	}
	grants = []string{outside}
	if _, ok := reader.Read(granted, 1<<10); !ok {
		t.Error("a directory granted later must be readable")
	}
}

func TestContextEnricherSkipsLinks(t *testing.T) {
	work, outside := resolvedTempDir(t), resolvedTempDir(t)
	writeTestFiles(t, outside, map[string]string{
		"secret": "func Leaked" + "() {}\ngo-version: 9.87\n" + leakedMarker,
		"go.mod": "module x\n\ngo 9.87\n",
	})
	writeTestFiles(t, work, map[string]string{".github/workflows/ci.yml": "x", "pair_test.go": "package p\n"})
	linkTestFile(t, filepath.Join(outside, "secret"), filepath.Join(work, ".github", "workflows", "other.yml"))
	linkTestFile(t, filepath.Join(outside, "secret"), filepath.Join(work, "pair.go"))
	linkTestFile(t, filepath.Join(outside, "go.mod"), filepath.Join(work, "go.mod"))

	e := NewContextEnricher(work)
	text := e.enrichWorkflow(filepath.Join(work, ".github", "workflows", "ci.yml")) +
		e.enrichTestFile(filepath.Join(work, "pair_test.go")) +
		e.readFileSummary(filepath.Join(work, "pair.go"), 3)
	for _, leaked := range []string{leakedMarker, "9.87", "Leaked"} {
		if strings.Contains(text, leaked) {
			t.Fatalf("a linked file reached the context: %s", text)
		}
	}
}

func TestWalkScopedFilesJudgesLinkTargets(t *testing.T) {
	work, outside := resolvedTempDir(t), resolvedTempDir(t)
	writeTestFiles(t, outside, map[string]string{"secret.txt": leakedMarker, "sub/deep.txt": leakedMarker})
	writeTestFiles(t, work, map[string]string{"real.txt": leakedMarker, ".env": leakedMarker})
	linkTestFile(t, filepath.Join(outside, "secret.txt"), filepath.Join(work, "out.txt"))
	linkTestFile(t, filepath.Join(work, ".env"), filepath.Join(work, "env.txt"))
	linkTestFile(t, filepath.Join(work, "real.txt"), filepath.Join(work, "inside.txt"))
	linkTestFile(t, outside, filepath.Join(work, "dir"))

	grep := NewGrepTool(work)
	got := resultText(executeTool(t, grep, map[string]any{"pattern": leakedMarker}))
	for name, want := range map[string]bool{"real.txt": true, "inside.txt": true, "out.txt": false, "env.txt": false, "deep.txt": false} {
		if strings.Contains(got, name+":") != want {
			t.Errorf("grep lists %s = %v, want %v:\n%s", name, !want, want, got)
		}
	}
	impact := NewCheckImpactTool(work)
	glob := NewGlobTool(work)
	for name, text := range map[string]string{
		"grep": got, "glob": resultText(executeTool(t, glob, map[string]any{"pattern": "./*.txt"})),
		"check_impact": resultText(executeTool(t, impact, map[string]any{"symbol": "Nowhere"})),
		"glob miss":    resultText(executeTool(t, glob, map[string]any{"pattern": "o*.txt"})),
	} {
		want := "2 linked file(s) or directories skipped"
		if name == "glob miss" {
			want = "1 linked file(s) or directories skipped (e.g. out.txt)"
		}
		if !strings.Contains(text, want) {
			t.Errorf("%s does not mention the skipped links:\n%s", name, text)
		}
	}
	for _, pattern := range []string{"dir/*.txt", "dir/sub/**/*.txt"} {
		if got := resultText(executeTool(t, grep, map[string]any{"pattern": leakedMarker, "glob": pattern})); strings.Contains(got, "secret.txt") || strings.Contains(got, "deep.txt") || !strings.Contains(got, "or directories skipped (e.g. ") {
			t.Errorf("glob %s left the workspace: %s", pattern, got)
		}
	}

	granted := NewGrepTool(work)
	granted.SetAllowedDirs([]string{outside})
	if got := resultText(executeTool(t, granted, map[string]any{"pattern": leakedMarker})); !strings.Contains(got, "out.txt") {
		t.Errorf("a link into a granted directory must stay searchable:\n%s", got)
	}
}

func TestRefactorPatternStaysInWorkspace(t *testing.T) {
	parent := resolvedTempDir(t)
	work := filepath.Join(parent, "work")
	writeTestFiles(t, parent, map[string]string{
		"work/a.go": "package a\n\nfunc Target() {}\n", "work/.env": "Target=" + leakedMarker,
		"outside.go": "package o // Target " + leakedMarker + "\n",
	})
	linkTestFile(t, filepath.Join(parent, "outside.go"), filepath.Join(work, "link.go"))
	tool := NewRefactorTool()
	tool.SetWorkDir(work)

	for _, operation := range []map[string]any{
		{"operation": "find_refs", "target_name": "Target"},
		{"operation": "rename", "old_name": "Target", "new_name": "Renamed"},
	} {
		for _, pattern := range []string{"../*.go", "x/../../*.go", filepath.Join(parent, "*.go")} {
			operation["pattern"] = pattern
			result := executeTool(t, tool, operation)
			if result.Success || strings.Contains(resultText(result), leakedMarker) || !strings.Contains(result.Error, "inside the workspace") {
				t.Errorf("%s with %s: %s", operation["operation"], pattern, resultText(result))
			}
		}
	}

	got := resultText(executeTool(t, tool, map[string]any{"operation": "find_refs", "target_name": "Target", "pattern": "./**/*"}))
	if strings.Contains(got, leakedMarker) || !strings.Contains(got, "a.go") || !strings.Contains(got, "1 credential-like file(s) skipped (e.g. .env)") {
		t.Fatalf("find_refs over every file:\n%s", got)
	}
}

func TestMoveRefusesGitSource(t *testing.T) {
	work := resolvedTempDir(t)
	writeTestFiles(t, work, map[string]string{".git/hooks/pre-commit": "x", "a.txt": "x"})
	tool := NewMoveTool(work)
	sources := []string{".git/hooks/pre-commit", ".git"}
	if _, err := os.Stat(filepath.Join(work, ".GIT")); err == nil {
		sources = append(sources, ".GIT/hooks/pre-commit")
	}
	for _, source := range sources {
		result := executeTool(t, tool, map[string]any{"source": filepath.Join(work, source), "destination": filepath.Join(work, "moved")})
		if result.Success || !strings.Contains(result.Error, ".git") {
			t.Errorf("move of %s: %s", source, resultText(result))
		}
	}
	if result := executeTool(t, tool, map[string]any{"source": filepath.Join(work, "a.txt"), "destination": filepath.Join(work, "b.txt")}); !result.Success {
		t.Errorf("ordinary move: %s", result.Error)
	}
}

func TestGitDiffWithholdsCredentialFiles(t *testing.T) {
	repo := setupGitRepo(t)
	writeTestFiles(t, repo, map[string]string{"sub/.env": "KEY=old-" + leakedMarker, "sub/app.go": "package app\n", "sub/old.pem": strings.Repeat(leakedMarker+"\n", 20), "top/.env": "A=1"})
	runTestGit(t, repo, "add", "-f", ".")
	runTestGit(t, repo, "commit", "-m", "files")
	writeTestFiles(t, repo, map[string]string{"sub/.env": "KEY=new-" + leakedMarker, "sub/app.go": "package app // changed\n", "top/.env": "A=2"})
	runTestGit(t, repo, "mv", "sub/old.pem", "sub/new.key")

	for _, work := range []string{repo, filepath.Join(repo, "sub")} {
		tool := NewGitDiffTool(work)
		for _, args := range []map[string]any{{"from": "HEAD"}, {"from": "HEAD", "file": filepath.Join(repo, "sub")}} {
			result := executeTool(t, tool, args)
			if !result.Success || strings.Contains(result.Content, leakedMarker) {
				t.Fatalf("%s %v: %s", work, args, resultText(result))
			}
			prefix := "sub/"
			if work != repo {
				prefix = ": " // named the way the file argument takes them
			}
			for _, want := range []string{"// changed", "Content withheld for", prefix + ".env", "old.pem", "new.key", "file=<path>"} {
				if !strings.Contains(result.Content, want) {
					t.Errorf("%s %v misses %q:\n%s", work, args, want, result.Content)
				}
			}
			if leaves := strings.Contains(result.Content, "top/.env"); leaves && work != repo {
				t.Errorf("a change outside the workspace was named:\n%s", result.Content)
			}
		}
		// The permission layer has approved this one by name.
		if result := executeTool(t, tool, map[string]any{"from": "HEAD", "file": filepath.Join(repo, "sub", ".env")}); !strings.Contains(result.Content, "new-"+leakedMarker) {
			t.Errorf("explicit file: %s", resultText(result))
		}
		if result := executeTool(t, tool, map[string]any{"from": "HEAD", "name_status": true}); !strings.Contains(result.Content, ".env") {
			t.Errorf("names must stay listed: %s", resultText(result))
		}
	}
	if result := executeTool(t, NewGitDiffTool(repo), map[string]any{"from": "HEAD:sub/.env", "file": filepath.Join(repo, "sub", "app.go")}); result.Success || strings.Contains(resultText(result), leakedMarker) {
		t.Errorf("a blob name must not stand in for a commit: %s", resultText(result))
	}
	blob, err := exec.Command("git", "-C", repo, "rev-parse", "HEAD:sub/.env").Output()
	if err != nil {
		t.Fatal(err)
	}
	if result := executeTool(t, NewGitDiffTool(repo), map[string]any{"from": strings.TrimSpace(string(blob)), "file": filepath.Join(repo, "sub", "app.go")}); result.Success || strings.Contains(resultText(result), leakedMarker) {
		t.Errorf("a blob id must not stand in for a commit: %s", resultText(result))
	}
}

func TestGitDiffAcceptsRanges(t *testing.T) {
	repo := setupGitRepo(t)
	for _, version := range []string{"one", "two"} {
		writeTestFiles(t, repo, map[string]string{"app.txt": version + "\n"})
		runTestGit(t, repo, "add", ".")
		runTestGit(t, repo, "commit", "-m", version)
	}
	runTestGit(t, repo, "tag", "-a", "v1", "-m", "v1")
	for _, from := range []string{"HEAD~1..HEAD", "HEAD~1...HEAD", "HEAD~1..", "HEAD^!", "HEAD~1..v1", "HEAD~1"} {
		if result := executeTool(t, NewGitDiffTool(repo), map[string]any{"from": from}); !strings.Contains(result.Content, "+two") {
			t.Errorf("%s: %s", from, resultText(result))
		}
	}
	for _, from := range []string{"HEAD~1..missing", "missing", "HEAD:app.txt..HEAD"} {
		if result := executeTool(t, NewGitDiffTool(repo), map[string]any{"from": from}); result.Success {
			t.Errorf("%s: %s", from, resultText(result))
		}
	}
}

func TestGitDiffMentionsChangedSubmodule(t *testing.T) {
	repo, lib := setupGitRepo(t), setupGitRepo(t)
	writeTestFiles(t, lib, map[string]string{"lib.txt": "one\n"})
	runTestGit(t, lib, "add", ".")
	runTestGit(t, lib, "commit", "-m", "one")
	writeTestFiles(t, repo, map[string]string{"app.txt": "one\n"})
	runTestGit(t, repo, "-c", "protocol.file.allow=always", "submodule", "add", lib, "lib")
	runTestGit(t, repo, "add", ".")
	runTestGit(t, repo, "commit", "-m", "one")
	writeTestFiles(t, repo, map[string]string{"app.txt": "two\n", "lib/lib.txt": "two\n"})
	for file, want := range map[string]bool{"": true, "lib": true, "app.txt": false} {
		args := map[string]any{}
		if file != "" {
			args["file"] = file
		}
		result := executeTool(t, NewGitDiffTool(repo), args)
		if strings.Contains(result.Content, "inside submodules") != want {
			t.Errorf("file %q: %s", file, resultText(result))
		}
	}
}

func TestDiffToolsHonorReadDenyRules(t *testing.T) {
	repo := setupGitRepo(t)
	writeTestFiles(t, repo, map[string]string{"private/a.txt": "old\n", "app.go": "package app\n"})
	runTestGit(t, repo, "add", "-f", ".")
	runTestGit(t, repo, "commit", "-m", "files")
	writeTestFiles(t, repo, map[string]string{"private/a.txt": leakedMarker, "private/new.txt": leakedMarker, "app.go": "package app // changed\n"})
	manager := permission.NewManager(nil, true)
	manager.SetRunToolRules(nil, []string{"read(./private/**)"})
	ctx := ContextWithLSPReadPolicy(t.Context(), manager, NewRegistry(), repo)
	for _, tool := range []Tool{NewGitDiffTool(repo), NewReviewChangesTool(repo)} {
		result, err := tool.Execute(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		text := resultText(result)
		if strings.Contains(text, leakedMarker) || !strings.Contains(text, "// changed") || !strings.Contains(text, "Read rule denies") {
			t.Errorf("%s: %s", tool.Name(), text)
		}
	}
}

// Batch and refactor know their files only at execution, so they refuse the
// project's own setup themselves, under any name a rename gives it.
func TestPatternToolsLeaveProjectSetupAlone(t *testing.T) {
	work := resolvedTempDir(t)
	writeTestFiles(t, work, map[string]string{".claude/skills/a/SKILL.md": "word", "docs/a.md": "word", "mcp.txt": "word"})
	batch := NewBatchTool(work)
	executeTool(t, batch, map[string]any{"operation": "replace", "pattern": "**/*.md", "search": "word", "replacement": "changed"})
	executeTool(t, batch, map[string]any{"operation": "rename", "files": []any{"mcp.txt"}, "rename_from": "mcp.txt", "rename_to": ".mcp.json"})
	refactor := NewRefactorTool()
	refactor.SetWorkDir(work)
	executeTool(t, refactor, map[string]any{"operation": "rename", "pattern": "**/*.md", "old_name": "word", "new_name": "changed"})
	if data, _ := os.ReadFile(filepath.Join(work, ".claude/skills/a/SKILL.md")); string(data) != "word" {
		t.Errorf("a skill was rewritten: %q", data)
	}
	if data, _ := os.ReadFile(filepath.Join(work, "docs/a.md")); string(data) != "changed" {
		t.Errorf("an ordinary file was not: %q", data)
	}
	if _, err := os.Lstat(filepath.Join(work, ".mcp.json")); err == nil {
		t.Error("a rename created .mcp.json")
	}

	// A skill can itself be the workspace.
	skill := filepath.Join(work, ".claude", "skills", "a")
	executeTool(t, NewBatchTool(skill), map[string]any{"operation": "replace", "pattern": "*.md", "search": "word", "replacement": "changed"})
	if data, _ := os.ReadFile(filepath.Join(skill, "SKILL.md")); string(data) != "changed" {
		t.Errorf("a skill opened as the workspace cannot be edited: %q", data)
	}
}

func TestBashExplainsReadOnlyProjectSetup(t *testing.T) {
	config := security.DefaultSandboxConfig()
	config.RequireSandbox = true
	repo := setupGitRepo(t)
	if policy := security.NewSandboxPolicy(repo, config); policy.Status(t.Context()).Status != "enforced" {
		t.Skip("no sandbox on this host")
	}
	writeTestFiles(t, repo, map[string]string{".claude/commands/x.md": "one\n"})
	runTestGit(t, repo, "add", "-f", ".")
	runTestGit(t, repo, "commit", "-m", "one")
	runTestGit(t, repo, "checkout", "-b", "feat")
	writeTestFiles(t, repo, map[string]string{".claude/commands/x.md": "two\n"})
	runTestGit(t, repo, "commit", "-am", "two")
	tool := NewBashTool(repo)
	result := executeTool(t, tool, map[string]any{"command": "git checkout -"})
	if !strings.Contains(result.Content, "do not commit them") {
		t.Errorf("the stale file is not explained: %s", resultText(result))
	}
	if result := executeTool(t, tool, map[string]any{"command": "cat .claude/commands/x.md"}); strings.Contains(result.Content, "Note:") {
		t.Errorf("an ordinary read got the note: %s", result.Content)
	}
}

func TestReviewChangesWithholdsTrackedCredentialFile(t *testing.T) {
	repo := setupGitRepo(t)
	writeTestFiles(t, repo, map[string]string{".env": "KEY=old", "app.go": "package app\n"})
	runTestGit(t, repo, "add", "-f", ".")
	runTestGit(t, repo, "commit", "-m", "files")
	writeTestFiles(t, repo, map[string]string{".env": "KEY=" + leakedMarker, "app.go": "package app // changed\n"})
	tool := NewReviewChangesTool(repo)
	for _, args := range []map[string]any{{}, {"file": ".env"}} {
		result := executeTool(t, tool, args)
		if strings.Contains(result.Content, leakedMarker) || !strings.Contains(result.Content, "content withheld: credential-like file; git_diff with file=.env") {
			t.Errorf("%v: %s", args, resultText(result))
		}
	}
	if result := executeTool(t, tool, nil); !strings.Contains(result.Content, "// changed") {
		t.Errorf("ordinary change missing: %s", resultText(result))
	}
}

func TestEditDoesNotQuoteCredentialFile(t *testing.T) {
	work := resolvedTempDir(t)
	content := "A=1\nKEY=" + leakedMarker + "\nDUP=x\nDUP=x\nB=2\n"
	writeTestFiles(t, work, map[string]string{".env": content, "plain.txt": content})
	cases := map[string]map[string]any{
		"missing text":   {"old_string": "KEY=" + leakedMarker[:12] + "-other\nDUP=y", "new_string": "z"},
		"ambiguous":      {"old_string": "DUP=x", "new_string": "z"},
		"multi missing":  {"edits": []any{map[string]any{"old_string": "nothing", "new_string": "z"}}},
		"line range":     {"line_start": 90, "line_end": 91, "new_string": "z"},
		"success":        {"old_string": "B=2", "new_string": "B=3"},
		"success insert": {"insert_after_line": 1, "new_string": "C=4"},
	}
	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			tool := NewEditTool(work)
			args["file_path"] = filepath.Join(work, ".env")
			result := executeTool(t, tool, args)
			data, _ := result.Data.(map[string]any)
			if display, _ := data["display_diff"].(string); strings.Contains(resultText(result)+display, leakedMarker) {
				t.Fatalf("credential-like file quoted: %s %s", resultText(result), display)
			}
			if strings.HasPrefix(name, "success") != result.Success {
				t.Fatalf("outcome: %s", resultText(result))
			}
			if name != "line range" && !strings.Contains(resultText(result), "withheld: credential-like file") {
				t.Errorf("the omission is not disclosed: %s", resultText(result))
			}
		})
	}
	result := executeTool(t, NewEditTool(work), map[string]any{"file_path": filepath.Join(work, "plain.txt"), "old_string": "B=2", "new_string": "B=3"})
	if !strings.Contains(result.Content, "DUP=x") {
		t.Errorf("an ordinary edit must keep its updated region: %s", resultText(result))
	}
}

func TestCredentialContentFollowsLinks(t *testing.T) {
	work := resolvedTempDir(t)
	writeTestFiles(t, work, map[string]string{".env": "x", "a.txt": "x"})
	linkTestFile(t, filepath.Join(work, ".env"), filepath.Join(work, "notes.txt"))
	validator := security.NewPathValidator([]string{work}, false)
	for name, want := range map[string]bool{".env": true, "notes.txt": true, "a.txt": false, "gone/.env": true, "gone.txt": false} {
		if got := credentialContent(filepath.Join(work, name), validator); got != want {
			t.Errorf("credentialContent(%s) = %v on %s", name, got, runtime.GOOS)
		}
	}
}
