package tools

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"gokin/internal/hooks"
	"gokin/internal/security"
	"gokin/internal/testkit"
)

func TestExecutorWorkspaceChangesToolResolutionAndCache(t *testing.T) {
	launch, checkout := testkit.ResolvedTempDir(t), testkit.ResolvedTempDir(t)
	makeBinding := func(dir, content string) ExecutorWorkspace {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "fixture.txt"), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		registry := NewRegistry()
		registry.MustRegister(NewReadTool(dir))
		registry.MustRegister(NewWriteTool(dir))
		return ExecutorWorkspace{
			Registry: registry, WorkDir: dir,
			AllowsPath: func(path string) bool {
				allowed, _ := security.IsPathWithinAny(path, []string{dir})
				return allowed
			},
			RequestAccess: func(context.Context, string, string) (bool, error) { return false, nil },
		}
	}
	first := makeBinding(launch, "original checkout")
	second := makeBinding(checkout, "selected checkout")
	executor := NewExecutor(first.Registry.(*Registry), nil, 5*time.Second)
	executor.SetToolCache(NewToolResultCache(DefaultCacheConfig()))
	var hookDirs []string
	if runtime.GOOS != "windows" {
		manager := hooks.NewManager(true, launch)
		manager.AddHook(&hooks.Hook{Name: "workspace-cwd", Type: hooks.PreTool, ToolName: "read", Command: "pwd -P", Enabled: true})
		manager.SetHandler(func(_ *hooks.Hook, output string, err error) {
			if err != nil {
				t.Error(err)
			}
			hookDirs = append(hookDirs, strings.TrimSpace(output))
		})
		executor.SetHooks(manager)
	}
	if err := executor.BindWorkspace(first); err != nil {
		t.Fatal(err)
	}
	args := map[string]any{"file_path": "fixture.txt"}
	read := func(ctx context.Context, want string) {
		t.Helper()
		result, err := executor.InvokeTool(ctx, "read", args)
		if err != nil || !result.Success || !strings.Contains(result.Content, want) {
			t.Fatalf("read = %+v, %v, want %q", result, err, want)
		}
	}
	processDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	read(t.Context(), "original checkout")
	stale, release, err := executor.beginWorkspaceCall(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := executor.BindWorkspace(second); err == nil {
		release()
		t.Fatal("binding changed while a call held the first workspace")
	}
	release()
	if err := executor.BindWorkspace(second); err != nil {
		t.Fatal(err)
	}
	read(t.Context(), "selected checkout")
	if runtime.GOOS != "windows" && (len(hookDirs) != 2 || hookDirs[0] != launch || hookDirs[1] != checkout) {
		t.Fatalf("hook working directories = %q", hookDirs)
	}
	staleResult, err := executor.InvokeTool(stale, "read", args)
	if err != nil || staleResult.Success || staleResult.PolicyBlock == nil {
		t.Fatalf("stale call crossed the workspace boundary: %+v, %v", staleResult, err)
	}
	outside, err := executor.InvokeTool(t.Context(), "read", map[string]any{"file_path": filepath.Join(launch, "fixture.txt")})
	if err != nil || outside.Success || outside.PolicyBlock == nil {
		t.Fatalf("original path retained its directory permission: %+v, %v", outside, err)
	}
	write, err := executor.InvokeTool(t.Context(), "write", map[string]any{"file_path": "new.txt", "content": "from the selected checkout"})
	if err != nil || !write.Success {
		t.Fatalf("write = %+v, %v", write, err)
	}
	if data, err := os.ReadFile(filepath.Join(checkout, "new.txt")); err != nil || string(data) != "from the selected checkout" {
		t.Fatalf("checkout write = %q, %v", data, err)
	}
	if _, err := os.Stat(filepath.Join(launch, "new.txt")); !os.IsNotExist(err) {
		t.Fatalf("write reached the launch directory: %v", err)
	}
	if current, err := os.Getwd(); err != nil || processDir != current {
		t.Fatalf("process cwd changed from %q to %q: %v", processDir, current, err)
	}
}

func TestExecutorWorkspaceControlExcludesConcurrentCalls(t *testing.T) {
	launch, checkout := testkit.ResolvedTempDir(t), testkit.ResolvedTempDir(t)
	registry := NewRegistry()
	registry.MustRegister(NewReadTool(launch))
	executor := NewExecutor(registry, nil, 5*time.Second)
	entered := make(chan struct{})
	finish := make(chan struct{})
	control := NewWorkspaceControlTool(EnterWorktreeName, func(ctx context.Context, _ map[string]any) (ToolResult, error) {
		nested, err := executor.InvokeTool(ctx, "read", map[string]any{"file_path": "fixture.txt"})
		if err != nil || nested.PolicyBlock == nil || nested.Success {
			t.Errorf("nested read crossed transition: %+v, %v", nested, err)
		}
		close(entered)
		select {
		case <-finish:
		case <-ctx.Done():
			return NewErrorResult(ctx.Err().Error()), nil
		}
		selected := NewRegistry()
		selected.MustRegister(NewReadTool(checkout))
		err = executor.BindToolWorkspace(ctx, ExecutorWorkspace{Registry: selected, WorkDir: checkout})
		return NewSuccessResult("entered"), err
	})
	registry.MustRegister(control)
	if err := executor.BindWorkspace(ExecutorWorkspace{Registry: registry, WorkDir: launch}); err != nil {
		t.Fatal(err)
	}
	if result, _ := control.Execute(t.Context(), nil); result.Success {
		t.Fatal("workspace control executed outside the executor")
	}
	out := make(chan ToolResult, 1)
	go func() {
		result, _ := executor.InvokeTool(t.Context(), EnterWorktreeName, nil)
		out <- result
	}()
	select {
	case <-entered:
	case result := <-out:
		t.Fatalf("workspace control returned before execution: %+v", result)
	case <-time.After(5 * time.Second):
		t.Fatal("workspace control did not start")
	}
	blocked, err := executor.InvokeTool(t.Context(), "read", map[string]any{"file_path": "fixture.txt"})
	close(finish)
	if err != nil || blocked.PolicyBlock == nil || blocked.Success {
		t.Fatalf("concurrent read crossed transition: %+v, %v", blocked, err)
	}
	result := <-out
	if !result.Success || executor.WorkspaceBinding().WorkDir != checkout {
		t.Fatalf("checkout binding = %q, result = %+v", executor.WorkspaceBinding().WorkDir, result)
	}
}

func TestWorkspaceControlPublishesShellDirectoryWithConversationFence(t *testing.T) {
	launch, checkout := testkit.ResolvedTempDir(t), testkit.ResolvedTempDir(t)
	nested := filepath.Join(launch, "nested")
	if err := os.Mkdir(nested, 0700); err != nil {
		t.Fatal(err)
	}
	registry := NewRegistry()
	shell := NewBashTool(launch)
	shell.session.SetWorkDir(nested)
	registry.MustRegister(shell)
	executor := NewExecutor(registry, nil, 5*time.Second)
	initial := ExecutorWorkspace{Registry: registry, WorkDir: launch}
	commits := 0
	var commitErr error
	enter := NewWorkspaceControlTool(EnterWorktreeName, func(ctx context.Context, _ map[string]any) (ToolResult, error) {
		selected := CloneForegroundWorktreeRegistry(registry, checkout, []string{"bash", EnterWorktreeName, ExitWorktreeName})
		err := executor.BindToolWorkspaceAfter(ctx, ExecutorWorkspace{Registry: selected, WorkDir: checkout}, func() error {
			commits++
			return commitErr
		})
		return NewSuccessResult("entered"), err
	})
	exit := NewWorkspaceControlTool(ExitWorktreeName, func(ctx context.Context, _ map[string]any) (ToolResult, error) {
		return NewSuccessResult("exited"), executor.BindToolWorkspace(ctx, initial)
	})
	registry.MustRegister(enter)
	registry.MustRegister(exit)
	if err := executor.BindWorkspace(initial); err != nil {
		t.Fatal(err)
	}

	stale := hooks.ContextWithCwdChanges(t.Context(), nil, func(context.Context, func() (string, string)) {})
	result, err := executor.InvokeTool(stale, EnterWorktreeName, nil)
	if err != nil || result.Success || commits != 0 || executor.WorkspaceBinding().WorkDir != launch {
		t.Fatalf("stale conversation switched workspace: %+v, %v", result, err)
	}
	commitErr = errors.New("fixture commit refused")
	result, err = executor.InvokeTool(t.Context(), EnterWorktreeName, nil)
	if err != nil || result.Success || commits != 1 || executor.WorkspaceBinding().WorkDir != launch {
		t.Fatalf("failed commit switched workspace: %+v, %v", result, err)
	}
	commitErr = nil

	var changes [][2]string
	ctx := hooks.ContextWithCwdChanges(t.Context(), func(_ context.Context, oldCwd, newCwd string) {
		changes = append(changes, [2]string{oldCwd, newCwd})
		if got := executor.WorkspaceBinding().ShellWorkingDirectory(); got != newCwd {
			t.Errorf("CwdChanged saw unpublished shell directory %q, want %q", got, newCwd)
		}
	})
	for _, name := range []string{EnterWorktreeName, ExitWorktreeName} {
		var args map[string]any
		if name == ExitWorktreeName {
			args = map[string]any{"action": "keep"}
		}
		result, err := executor.InvokeTool(ctx, name, args)
		if err != nil || !result.Success {
			t.Fatalf("%s = %+v, %v", name, result, err)
		}
	}
	if len(changes) != 2 || changes[0] != [2]string{nested, checkout} || changes[1] != [2]string{checkout, nested} {
		t.Fatalf("shell directory transitions = %v", changes)
	}
}

func TestForegroundWorktreeShellScopesPolicyAndDropsLaunchGrants(t *testing.T) {
	launch, checkout, extra := testkit.ResolvedTempDir(t), testkit.ResolvedTempDir(t), testkit.ResolvedTempDir(t)
	base := NewRegistry()
	shell := NewBashTool(launch)
	shell.SetTimeout(7 * time.Second)
	shell.SetAllowedDirs([]string{extra})
	config := security.DefaultSandboxConfig()
	config.Enabled, config.RequireSandbox, config.AllowNetwork = true, true, false
	shell.SetSandboxPolicy(security.NewSandboxPolicy(launch, config))
	base.MustRegister(shell)

	selected, _ := CloneForegroundWorktreeRegistry(base, checkout, []string{"bash"}).Get("bash")
	bash := selected.(*BashTool)
	if bash.WorkingDirectory() != checkout || bash.workspaceRoot != checkout || bash.timeout != 7*time.Second {
		t.Fatalf("selected shell has wrong cwd, boundary, or timeout")
	}
	if bash.sandboxPolicy == shell.sandboxPolicy || !bash.sandboxPolicy.Required() || bash.sandboxPolicy.Config().AllowNetwork || len(bash.sandboxDirs) != 0 {
		t.Fatal("selected shell lost sandbox policy or inherited launch directory grants")
	}
	if bash.ManagedWorkspaceApplyBackModeEnabled() || bash.Declaration().Parameters.Properties["run_in_background"] != nil {
		t.Fatal("foreground shell inherited an apply-back or background mode")
	}
	if err := bash.Validate(map[string]any{"command": "printf ready", "run_in_background": true}); err == nil {
		t.Fatal("background command bypassed the selected shell's runtime validation")
	}
	t.Run("enforced", func(t *testing.T) {
		if status := bash.SandboxStatus(t.Context()); status.Status != "enforced" {
			t.Skipf("system sandbox unavailable: %s", status.Reason)
		}
		result, err := bash.Execute(t.Context(), map[string]any{"command": "echo selected > local.txt"})
		if err != nil || !result.Success {
			t.Fatalf("selected checkout write: %+v, %v", result, err)
		}
		data, err := os.ReadFile(filepath.Join(checkout, "local.txt"))
		if err != nil || string(data) != "selected\n" {
			t.Fatalf("selected checkout file = %q, %v", data, err)
		}
		for _, dir := range []string{launch, extra} {
			path := filepath.Join(dir, "outside.txt")
			result, err := bash.Execute(t.Context(), map[string]any{"command": "echo outside > " + shellSingleQuote(path)})
			if err != nil || result.Success {
				t.Fatalf("selected checkout wrote outside its boundary: %+v, %v", result, err)
			}
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatalf("outside file exists: %v", err)
			}
		}
	})
}
