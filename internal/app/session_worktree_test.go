package app

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"gokin/internal/chat"
	"gokin/internal/commands"
	"gokin/internal/gitexec"
	"gokin/internal/permission"
	"gokin/internal/testkit"
	"gokin/internal/tools"
)

func TestClearPreservesEnteredWorktreeOnResume(t *testing.T) {
	a := newRewindApp(t)
	checkout := filepath.Join(a.workDir, ".claude", "worktrees", "clear")
	for _, args := range [][]string{
		{"init", "-qb", "main"},
		{"-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "--allow-empty", "-qm", "base"},
		{"worktree", "add", "--detach", checkout, "HEAD"},
	} {
		if _, err := gitexec.RunWorktreeGit(t.Context(), a.workDir, args...); err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
	}
	for dir, content := range map[string]string{a.workDir: "launch fixture", checkout: "worktree fixture"} {
		if err := os.WriteFile(filepath.Join(dir, "fixture.txt"), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	options := BuildOptions{
		NonInteractive:               true,
		StartupToolCapabilityAllowed: []string{tools.EnterWorktreeName, tools.ExitWorktreeName, "read"},
		CreateSessionWorktree: func(context.Context, string, string) (string, gitexec.CreatedWorktree, error) {
			return checkout, gitexec.CreatedWorktree{}, nil
		},
		IdentifyActiveWorktree: func(_ context.Context, target gitexec.RegisteredWorktree) (*chat.ActiveWorktree, error) {
			return &chat.ActiveWorktree{Path: target.Path, RepositoryID: "repository", CheckoutID: "checkout", OwnershipID: "source-owner"}, nil
		},
		ValidateActiveWorktree: func(_ context.Context, _ string, saved *chat.ActiveWorktree) (gitexec.RegisteredWorktree, bool, error) {
			current, err := gitexec.RegisteredWorktreeAt(saved.Path)
			return current, false, err
		},
	}
	installControls := func(application *App) {
		t.Helper()
		application.registry = tools.NewRegistry()
		application.registry.MustRegister(tools.NewReadTool(a.workDir))
		application.executor = tools.NewExecutor(application.registry, nil, 5*time.Second)
		if err := application.executor.BindWorkspace(tools.ExecutorWorkspace{Registry: application.registry, WorkDir: a.workDir}); err != nil {
			t.Fatal(err)
		}
		builder := &Builder{ctx: t.Context(), workDir: a.workDir, cfg: a.config, options: options,
			session: application.session, registry: application.registry, executor: application.executor}
		if err := builder.registerSessionWorktreeTools(); err != nil {
			t.Fatal(err)
		}
		application.restoreActiveWorktree = builder.restoreActiveWorktree
	}
	invoke := func(application *App, name string, args map[string]any) string {
		t.Helper()
		result, err := application.executor.InvokeTool(t.Context(), name, args)
		if err != nil || !result.Success {
			t.Fatalf("%s: %+v, %v", name, result, err)
		}
		return result.Content
	}
	readCheckout := func(application *App) {
		t.Helper()
		if got := invoke(application, "read", map[string]any{"file_path": "fixture.txt"}); !strings.Contains(got, "worktree fixture") {
			t.Fatalf("read used the wrong checkout: %s", got)
		}
	}
	installControls(a)
	invoke(a, tools.EnterWorktreeName, map[string]any{"path": checkout})
	readCheckout(a)
	a.session.AddUserMessage("previous conversation")
	before := a.session.GetState()
	a.commandHandler = commands.NewHandler()
	if _, _, _, handled, err := a.headlessSlashCommand(t.Context(), "/clear"); err != nil || !handled {
		t.Fatalf("/clear: handled=%v, err=%v", handled, err)
	}
	freshID := a.session.GetID()
	if freshID == before.ID || len(a.session.GetHistory()) != 0 || before.ActiveWorktree == nil || before.ActiveWorktree.OwnershipID != "source-owner" {
		t.Fatal("fixture did not enter a worktree and rotate the conversation")
	}
	readCheckout(a)
	want := *before.ActiveWorktree
	want.OwnershipID = ""
	if live := a.session.ActiveWorktree(); live == nil || *live != want {
		t.Fatalf("fresh live binding = %+v, want %+v", live, want)
	}
	history, err := chat.NewHistoryManager()
	if err != nil {
		t.Fatal(err)
	}
	saved, err := history.LoadFull(freshID)
	if err != nil || saved.WorkDir != a.workDir || saved.ActiveWorktree == nil || *saved.ActiveWorktree != want {
		t.Fatalf("fresh persisted binding = %+v, err=%v", saved, err)
	}
	old, err := history.LoadFull(before.ID)
	if err != nil || old.ActiveWorktree == nil || *old.ActiveWorktree != *before.ActiveWorktree || len(old.History) != 1 {
		t.Fatalf("previous persisted binding = %+v, err=%v", old, err)
	}
	invoke(a, tools.ExitWorktreeName, map[string]any{"action": "keep"})
	resumed := &App{session: chat.NewSession()}
	if err := resumed.session.RestoreFromState(saved); err != nil {
		t.Fatal(err)
	}
	options.ResumeActiveWorktree = true
	installControls(resumed)
	if missing, err := resumed.RestoreActiveWorktree(t.Context()); err != nil || missing != "" {
		t.Fatalf("restore worktree: missing=%q, err=%v", missing, err)
	}
	readCheckout(resumed)
	result, err := resumed.executor.InvokeTool(t.Context(), tools.ExitWorktreeName, map[string]any{"action": "remove"})
	if err != nil || result.Success || !strings.Contains(result.Error, "does not own the worktree") {
		t.Fatalf("resumed session gained removal authority: %+v, %v", result, err)
	}
	invoke(resumed, tools.ExitWorktreeName, map[string]any{"action": "keep"})
}

func TestWorktreeWritesKeepCheckoutIdentityInVerificationAndEvidence(t *testing.T) {
	a, executor, _, launchCheck := callerReviewGateApp(t)
	// A launch from a repository subdirectory leaves the managed checkout
	// outside the launch directory. Its paths must still reach the caller.
	checkout := testkit.ResolvedTempDir(t)
	if err := os.WriteFile(filepath.Join(checkout, "go.mod"), []byte("module example.com/worktree\n\ngo 1.23\n"), 0600); err != nil {
		t.Fatal(err)
	}
	registry := tools.NewRegistry()
	registry.MustRegister(tools.NewWriteTool(checkout))
	worktreeCheck := &appHeadlessScriptedTool{name: "verify_code", results: []tools.ToolResult{tools.NewSuccessResult("checked selected worktree")}}
	registry.MustRegister(worktreeCheck)
	rules := permission.DefaultRules()
	rules.SetPolicy("write", permission.LevelAllow)
	rules.SetPolicy("verify_code", permission.LevelAllow)
	executor.SetPermissions(permission.NewManager(rules, true))
	a.headlessRunActive = true
	a.config.DoneGate.FailClosed = true
	a.config.DoneGate.AutoFixAttempts = 0
	a.responseTouchedPaths = nil
	launch := tools.ExecutorWorkspace{Registry: a.registry, WorkDir: a.workDir}

	if err := executor.BindWorkspace(tools.ExecutorWorkspace{Registry: registry, WorkDir: checkout}); err != nil {
		t.Fatal(err)
	}
	args := map[string]any{"file_path": "m.go", "content": "package worktree\n"}
	result, err := executor.InvokeTool(t.Context(), "write", args)
	if err != nil || !result.Success {
		t.Fatalf("write = %+v, %v", result, err)
	}
	a.recordResponseTouchedPaths("write", args, result)
	outside := filepath.Join(a.workDir, "m.go")
	result, err = executor.InvokeTool(t.Context(), "write", map[string]any{"file_path": outside, "content": "outside checkout"})
	if err != nil || result.Success {
		t.Fatalf("write reached launch checkout: %+v, %v", result, err)
	}
	if _, err := os.Stat(outside); !os.IsNotExist(err) {
		t.Fatalf("unexpected launch file: %v", err)
	}
	want := []string{filepath.Join(checkout, "m.go")}
	if !slices.Equal(a.headlessFilesChanged, want) || !slices.Equal(a.snapshotResponseTouchedPaths(), want) {
		t.Fatalf("changed = %v, touched = %v, want %v", a.headlessFilesChanged, a.snapshotResponseTouchedPaths(), want)
	}
	if !a.enforceDoneGate(t.Context(), "Add m.go") || worktreeCheck.CallCount() == 0 || launchCheck.CallCount() != 0 {
		t.Fatalf("active-checkout verification: worktree=%d launch=%d", worktreeCheck.CallCount(), launchCheck.CallCount())
	}
	if err := executor.BindWorkspace(launch); err != nil {
		t.Fatal(err)
	}
	if a.enforceDoneGate(t.Context(), "Add m.go") || launchCheck.CallCount() != 0 {
		t.Fatal("verification used the launch checkout for edits in an inactive worktree")
	}
}

func TestWorktreeFileSnapshotsRewindTheEditedCheckout(t *testing.T) {
	a := newRewindApp(t)
	checkout := testkit.ResolvedTempDir(t)
	for dir, content := range map[string]string{a.workDir: "launch", checkout: "before"} {
		if err := os.WriteFile(filepath.Join(dir, "fixture.txt"), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	writer := tools.NewWriteTool(a.workDir)
	writer.SetUndoManager(a.undoManager)
	a.registry.MustRegister(writer)
	a.executor = tools.NewExecutor(a.registry, nil, 5*time.Second)
	a.captureTurnRewind("change the managed checkout")

	active := tools.CloneForegroundWorktreeRegistry(a.registry, checkout, []string{"write"})
	if err := a.executor.BindWorkspace(tools.ExecutorWorkspace{Registry: active, WorkDir: checkout}); err != nil {
		t.Fatal(err)
	}
	result, err := a.executor.InvokeTool(t.Context(), "write", map[string]any{"file_path": "fixture.txt", "content": "edited"})
	if err != nil || !result.Success {
		t.Fatalf("write = %+v, %v", result, err)
	}
	if err := a.executor.BindWorkspace(tools.ExecutorWorkspace{Registry: a.registry, WorkDir: a.workDir}); err != nil {
		t.Fatal(err)
	}
	points, err := a.ListRewindPoints(t.Context())
	if err != nil || len(points) != 1 || len(points[0].Events) != 1 {
		t.Fatalf("rewind points = %+v, %v", points, err)
	}
	if _, err := a.RewindToPoint(t.Context(), points[0].ID, "code"); err != nil {
		t.Fatal(err)
	}
	for dir, want := range map[string]string{a.workDir: "launch", checkout: "before"} {
		data, err := os.ReadFile(filepath.Join(dir, "fixture.txt"))
		if err != nil || string(data) != want {
			t.Fatalf("%s contains %q, %v, want %q", dir, data, err, want)
		}
	}
}
