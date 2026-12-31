package tools

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"gokin/internal/tasks"
	"gokin/internal/testkit"

	"google.golang.org/genai"
)

func TestMakeRunsThatSkipRecipesAreNotVerification(t *testing.T) {
	for _, args := range []string{
		"--just-print", "--dry-run", "--recon", "--just-p", "-n", "-sn", "-j4 -n", "-q", "--question", "-t", "--touch",
		"-i", "-ki", "--ignore-errors", "--version", "-h", "SHELL=true", "SHELL:=true", ".SHELLFLAGS=-n", "MAKEFLAGS=n", "-- SHELL=true",
	} {
		if command := "make test " + args; IsVerificationCommand(command) {
			t.Errorf("%q runs no recipe or hides its failure", command)
		}
	}
	for _, args := range []string{"", "-j4", "-k", "-s", "-Cinternal", "-C internal", "-Wmain.go", "--no-print-directory", "--jobs=4", "VERBOSE=1", "TESTFLAGS=-v"} {
		if command := "make test " + args; !IsVerificationCommand(command) {
			t.Errorf("missed check %q", command)
		}
	}
	for _, command := range []string{"gradle test -m", "./gradlew build -m"} {
		if IsVerificationCommand(command) {
			t.Errorf("dry run accepted: %q", command)
		}
	}
}

func TestMakeDryRunLeavesNoReceipt(t *testing.T) {
	if _, err := exec.LookPath("make"); err != nil {
		t.Skip("requires local make")
	}
	e, root := outcomeExecutor(t)
	if err := os.WriteFile(filepath.Join(root, "Makefile"), []byte("test:\n\t@false\n"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, state := ContextWithHeadlessPermissions(t.Context(), false, "default")
	for _, tc := range []struct{ command, want string }{{"make test --just-print", "not_run"}, {"make test", "failed"}} {
		e.executeTool(ctx, &genai.FunctionCall{ID: tc.command, Name: "bash", Args: map[string]any{"command": tc.command}})
		if got := state.Verification(); got.Status != tc.want {
			t.Fatalf("%s: %+v", tc.command, got)
		}
	}
}

func outcomeExecutor(t *testing.T, extra ...func(root string) Tool) (*Executor, string) {
	t.Helper()
	root := testkit.ResolvedTempDir(t)
	manager := tasks.NewManager(root)
	t.Cleanup(manager.CancelAll)
	bash := NewBashTool(root)
	bash.SetSandboxEnabled(false)
	bash.SetTaskManager(manager)
	registry := NewRegistry()
	registry.MustRegister(bash)
	registry.MustRegister(NewWriteTool(root))
	for _, tool := range extra {
		registry.MustRegister(tool(root))
	}
	e := NewExecutor(registry, nil, time.Minute)
	e.SetWorkDir(root)
	return e, root
}

func TestPromotedCheckIsRecordedWhenItEnds(t *testing.T) {
	if _, err := exec.LookPath("make"); err != nil {
		t.Skip("requires local make")
	}
	for _, tc := range []struct {
		name, exit   string
		edit         bool
		before, want string
	}{
		{"passes", "0", false, "", "passed"},
		{"fails", "1", false, "", "failed"},
		{"clears its own failure", "0", false, "failed", "passed"},
		{"files changed meanwhile", "0", true, "", "not_run"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, root := outcomeExecutor(t)
			body := "test:\n\t@while [ ! -e release ]; do sleep 0.02; done; rm release; exit " + tc.exit + "\n"
			if err := os.WriteFile(filepath.Join(root, "Makefile"), []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
			ctx, state := ContextWithHeadlessPermissions(t.Context(), false, "default")
			call := &genai.FunctionCall{ID: "check", Name: "bash", Args: map[string]any{"command": "make test"}}
			running := "not_run"
			if tc.before != "" {
				ObserveHeadlessToolResult(ctx, call, NewErrorResult("failed before"))
				running = tc.before
			}
			finished := make(chan struct{})
			ctx = WithShellTaskObserver(ctx, func(_ context.Context, task ShellTask) func(tasks.Info) {
				go task.Promote()
				return func(tasks.Info) { close(finished) }
			})
			result := e.executeTool(ctx, call)
			if !result.Success || !result.StillRunning() {
				t.Fatalf("not promoted: %+v", result)
			}
			if got := state.Verification(); got.Status != running {
				t.Fatalf("a running check reported %+v, want %s", got, running)
			}
			if tc.edit {
				if r := e.executeTool(ctx, &genai.FunctionCall{ID: "edit", Name: "write", Args: map[string]any{
					"file_path": filepath.Join(root, "new.go"), "content": "package demo\n"}}); !r.Success {
					t.Fatal(r)
				}
			}
			// The recipe removes it, so the workspace ends unchanged.
			if err := os.WriteFile(filepath.Join(root, "release"), nil, 0600); err != nil {
				t.Fatal(err)
			}
			select {
			case <-finished:
			case <-time.After(10 * time.Second):
				t.Fatal("promoted command did not finish")
			}
			if got := state.Verification(); got.Status != tc.want {
				t.Fatalf("receipt %+v, want %s", got, tc.want)
			}
		})
	}
}

func TestStalePromotedCheckNeverReplacesANewerOutcome(t *testing.T) {
	if _, err := exec.LookPath("make"); err != nil {
		t.Skip("requires local make")
	}
	for _, tc := range []struct {
		name, old, new, want string
		order                [2]string
	}{
		{"stale pass ends last", "0", "1", "failed", [2]string{"new", "old"}},
		{"stale pass ends first", "0", "1", "failed", [2]string{"old", "new"}},
		{"stale failure ends last", "1", "0", "passed", [2]string{"new", "old"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, root := outcomeExecutor(t)
			control := t.TempDir() // outside of the observed workspace
			body := "test:\n\t@cd " + control + "; if mkdir started 2>/dev/null; then run=old code=" + tc.old + "; else run=new code=" + tc.new + "; fi; " +
				"while [ ! -e $$run ]; do sleep 0.02; done; exit $$code\n"
			if err := os.WriteFile(filepath.Join(root, "Makefile"), []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
			ctx, state := ContextWithHeadlessPermissions(t.Context(), false, "default")
			finished := map[string]chan struct{}{"old": make(chan struct{}), "new": make(chan struct{})}
			start := func(run string) {
				ctx := WithShellTaskObserver(ctx, func(_ context.Context, task ShellTask) func(tasks.Info) {
					go task.Promote()
					return func(tasks.Info) { close(finished[run]) }
				})
				result := e.executeTool(ctx, &genai.FunctionCall{ID: run, Name: "bash", Args: map[string]any{"command": "make test"}})
				if !result.Success || !result.StillRunning() {
					t.Fatalf("not promoted: %+v", result)
				}
			}
			start("old")
			for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
				if _, err := os.Stat(filepath.Join(control, "started")); err == nil {
					break
				} else if time.Now().After(deadline) {
					t.Fatal("the first run did not start")
				}
			}
			if r := e.executeTool(ctx, &genai.FunctionCall{ID: "edit", Name: "write", Args: map[string]any{
				"file_path": filepath.Join(root, "new.go"), "content": "package demo\n"}}); !r.Success {
				t.Fatal(r)
			}
			start("new")
			for _, run := range tc.order {
				if err := os.WriteFile(filepath.Join(control, run), nil, 0600); err != nil {
					t.Fatal(err)
				}
				select {
				case <-finished[run]:
				case <-time.After(10 * time.Second):
					t.Fatalf("the %s run did not finish", run)
				}
			}
			if got := state.Verification(); got.Status != tc.want {
				t.Fatalf("receipt %+v, want %s", got, tc.want)
			}
		})
	}
}

func TestSharedWriteNoticeIsNotACheckOutcome(t *testing.T) {
	ctx, state := ContextWithHeadlessPermissions(t.Context(), false, "default")
	call := &genai.FunctionCall{Name: "bash", Args: map[string]any{"command": "go test ./..."}}
	root := testkit.ResolvedTempDir(t)
	var tracker WorkspaceWriteTracker
	bothRunning, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		tracker.Observe(ctx, root, "bash", map[string]any{"command": "make gen"}, func(context.Context) (ToolResult, error) {
			close(bothRunning)
			<-release
			return NewSuccessResult(""), nil
		}, nil)
	}()
	<-bothRunning
	result, _ := tracker.Observe(ctx, root, "bash", call.Args, func(context.Context) (ToolResult, error) {
		return NewErrorResult("tests failed"), nil
	}, func(result ToolResult, _ bool) { ObserveHeadlessToolResult(ctx, call, result) })
	ObserveHeadlessToolResult(ctx, call, result)
	close(release)
	<-done
	if got := state.Verification(); got.Status != "failed" {
		t.Fatalf("another command's writes changed the outcome to %+v", got)
	}
}

func TestGitBranchCheckoutMakesChecksStale(t *testing.T) {
	git := func(t *testing.T, root string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.name=T", "-c", "user.email=t@example.invalid"}, args...)...)
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s %v", args, out, err)
		}
	}
	for name, tc := range map[string]struct {
		args    map[string]any
		paths   []string
		success bool
		want    string
	}{
		"switch":         {map[string]any{"action": "switch", "name": "other"}, []string{"m.go"}, true, "not_run"},
		"create from":    {map[string]any{"action": "create", "name": "new", "from": "other"}, []string{"m.go"}, true, "not_run"},
		"merge":          {map[string]any{"action": "merge", "name": "other"}, []string{"m.go"}, true, "not_run"},
		"merge conflict": {map[string]any{"action": "merge", "name": "conflict"}, []string{"m.go"}, false, "not_run"},
		"same tree":      {map[string]any{"action": "switch", "name": "same"}, nil, true, "passed"},
		"create":         {map[string]any{"action": "create", "name": "new"}, nil, true, "passed"},
		"list":           {map[string]any{"action": "list"}, nil, true, "passed"},
	} {
		t.Run(name, func(t *testing.T) {
			e, root := outcomeExecutor(t, func(root string) Tool { return NewGitBranchTool(root) })
			t.Setenv("GIT_AUTHOR_NAME", "T")
			t.Setenv("GIT_AUTHOR_EMAIL", "t@example.invalid")
			t.Setenv("GIT_COMMITTER_NAME", "T")
			t.Setenv("GIT_COMMITTER_EMAIL", "t@example.invalid")
			commit := func(content string) {
				if err := os.WriteFile(filepath.Join(root, "m.go"), []byte(content), 0600); err != nil {
					t.Fatal(err)
				}
				git(t, root, "add", ".")
				git(t, root, "commit", "-qm", content)
			}
			git(t, root, "init", "-q", "-b", "main")
			commit("package one\n")
			git(t, root, "checkout", "-qb", "conflict")
			commit("package conflict\n")
			git(t, root, "checkout", "-q", "main")
			if name == "merge conflict" {
				commit("package main\n")
			}
			git(t, root, "branch", "same")
			git(t, root, "checkout", "-qb", "other")
			commit("package other\n")
			git(t, root, "checkout", "-q", "main")

			ctx, state := ContextWithHeadlessPermissions(t.Context(), false, "default")
			RecordHeadlessVerification(ctx, "earlier tests", "passed")
			result := e.executeTool(ctx, &genai.FunctionCall{ID: "branch", Name: "git_branch", Args: tc.args})
			var paths []string
			for _, path := range WrittenPathsFromResult(result) {
				rel, _ := filepath.Rel(root, path)
				paths = append(paths, rel)
			}
			if result.Success != tc.success || !reflect.DeepEqual(paths, tc.paths) || strings.Contains(result.Content, "/undo") {
				t.Fatalf("paths=%v result=%+v", paths, result)
			}
			if got := state.Verification(); got.Status != tc.want {
				t.Fatalf("receipt %+v, want %s", got, tc.want)
			}
		})
	}
}

func TestOlderForegroundRunKeepsNewerOutcome(t *testing.T) {
	e, root := outcomeExecutor(t)
	control := t.TempDir()
	makefile := "test:\n\t@cd " + control + "; if mkdir started 2>/dev/null; then while [ ! -e old ]; do sleep 0.02; done; exit 0; else exit 1; fi\n"
	if err := os.WriteFile(filepath.Join(root, "Makefile"), []byte(makefile), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, state := ContextWithHeadlessPermissions(t.Context(), false, "default")
	// A second agent working in the same workspace.
	bash := NewBashTool(root)
	bash.SetSandboxEnabled(false)
	registry := NewRegistry()
	registry.MustRegister(bash)
	other := NewExecutor(registry, nil, time.Minute)
	other.SetWorkDir(root)
	test := func(e *Executor, id string) ToolResult {
		return e.executeTool(ctx, &genai.FunctionCall{ID: id, Name: "bash", Args: map[string]any{"command": "make test"}})
	}
	done := make(chan ToolResult, 1)
	go func() { done <- test(other, "old") }()
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(filepath.Join(control, "started")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the first run did not start")
		}
	}
	edit := e.executeTool(ctx, &genai.FunctionCall{ID: "edit", Name: "write", Args: map[string]any{
		"file_path": filepath.Join(root, "new.go"), "content": "package demo\n"}})
	if !edit.Success || test(e, "new").Success {
		t.Fatalf("setup: %+v", edit)
	}
	if err := os.WriteFile(filepath.Join(control, "old"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if result := <-done; !result.Success {
		t.Fatalf("the first run failed: %+v", result)
	}
	if got := state.Verification(); got.Status != "failed" {
		t.Fatalf("a run from before the edit replaced a newer failure: %+v", got)
	}
}
