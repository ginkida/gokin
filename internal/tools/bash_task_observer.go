package tools

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os/exec"
	"time"

	"gokin/internal/hooks"
	"gokin/internal/logging"
	"gokin/internal/tasks"
)

// ShellTask identifies one live Bash invocation in the streaming SDK.
type ShellTask struct {
	ID, ToolUseID, Description string
	Cancel                     func()
	Promote                    func() bool
	Done                       <-chan struct{}
	ReadOutput                 func() tasks.SDKOutputTail
}

type shellTaskObserverKey struct{}
type modelShellInvocationKey struct{}

func sdkShellTaskEnabled(ctx context.Context) bool {
	modelCall, _ := ctx.Value(modelShellInvocationKey{}).(bool)
	return modelCall && ctx.Value(shellTaskObserverKey{}) != nil &&
		hooks.RuntimeInfoFromContext(ctx).ToolUseID != "" && !hooks.AgentHookActive(ctx)
}

func (t *BashTool) canBackgroundForegroundShell(ctx context.Context) bool {
	return t.backgroundAllowed && t.taskManager != nil && !t.managedWorkspaceApplyBack && sdkShellTaskEnabled(ctx)
}

func WithShellTaskObserver(ctx context.Context, start func(context.Context, ShellTask) func(tasks.Info)) context.Context {
	return context.WithValue(ctx, shellTaskObserverKey{}, start)
}

const sdkBackgroundBashLimit = 30 * time.Minute

type foregroundShellOutput struct {
	io.Writer
	detached <-chan struct{}
}

func (w foregroundShellOutput) Write(p []byte) (int, error) {
	select {
	case <-w.detached:
		return len(p), nil
	default:
		return w.Writer.Write(p)
	}
}

func (t *BashTool) waitSDKShell(ctx context.Context, cmd *exec.Cmd, command, description string, timeout time.Duration, cleanup func(), probe *bashCwdProbe) (ToolResult, error) {
	var stdout, stderr bytes.Buffer
	var directory string
	detached := make(chan struct{})
	task, err := t.taskManager.StartPreparedShell(ctx, cmd, command, func() {
		directory = probe.directory()
		probe.close()
		cleanup()
	}, func() {
		reapLeftoverBashDescendants(cmd)
	}, foregroundShellOutput{&stdout, detached}, foregroundShellOutput{&stderr, detached})
	if err != nil {
		cleanup()
		probe.close()
		return startCommandErrorResult(ctx, err), nil
	}
	observeShellTask(ctx, task, description, func() bool {
		return task.DetachPreparedShell(ctx, sdkBackgroundBashLimit, detached)
	})
	select {
	case <-detached:
	case <-task.Done():
	case <-ctx.Done():
		// If promotion already won, the manager owns cancellation.
		task.CancelIfForeground()
	}
	select {
	case <-detached:
		result := shellBackgroundResult(task.ID, task.Output.FilePath(), true)
		result.detachedBashProcess = true
		return result, nil
	default:
	}
	<-task.Done()
	if ctx.Err() != nil {
		return interruptedCommandResult(ctx, timeout, t.backgroundAllowed), nil
	}
	t.updateSessionFromPWD(directory)
	info := task.GetInfo()
	if task.GetStatus() == tasks.StatusCompleted {
		return t.buildResult(stdout.String(), stderr.String()), nil
	}
	if info.ExitCode >= 0 {
		return t.buildExitResult(command, stdout.String(), stderr.String(), info.ExitCode), nil
	}
	return NewErrorResult(fmt.Sprintf("command failed: %s", info.Error)), nil
}

func observeShellTask(ctx context.Context, task *tasks.Task, description string, promote func() bool) {
	if !sdkShellTaskEnabled(ctx) {
		return
	}
	start := ctx.Value(shellTaskObserverKey{}).(func(context.Context, ShellTask) func(tasks.Info))
	info := hooks.RuntimeInfoFromContext(ctx)
	done := make(chan struct{})
	finish := start(ctx, ShellTask{
		ID: task.ID, ToolUseID: info.ToolUseID, Description: description,
		Cancel: task.Cancel, Promote: promote, Done: done, ReadOutput: task.SDKOutputTail,
	})
	if finish == nil {
		close(done)
		return
	}
	var timer *time.Timer
	if promote == nil {
		timer = time.AfterFunc(sdkBackgroundBashLimit, task.Cancel)
	}
	go func() {
		defer close(done)
		if timer != nil {
			defer timer.Stop()
		}
		defer func() {
			if value := recover(); value != nil {
				logging.Error("shell task observer panicked", "task_id", task.ID, "panic", value, "stack", logging.PanicStack())
			}
		}()
		<-task.Done()
		finish(task.GetInfo())
	}()
}
