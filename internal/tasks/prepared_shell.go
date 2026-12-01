package tasks

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"time"
)

// StartPreparedShell tracks the exact command prepared by the foreground Bash
// tool, including its approved sandbox, environment and input. On success it
// owns Wait and cleanup. Foreground stdout/stderr remain separate.
func (m *Manager) StartPreparedShell(ctx context.Context, cmd *exec.Cmd, command string, cleanup, reap func(), stdout, stderr io.Writer) (*Task, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	m.counter++
	id := fmt.Sprintf("task_%d_%d_%d", time.Now().UnixNano(), os.Getpid(), m.counter)
	m.mu.Unlock()
	task := NewTask(id, command, cmd.Dir)
	task.Output.sdkTail = make([]byte, 0, sdkOutputLimit)
	if err := task.Output.setTaskOutputFile(cmd.Dir, id); err != nil {
		fmt.Fprintf(&task.Output, "[warning: file-backed output unavailable: %s]\n", err)
	}
	cmd.Stdout = io.MultiWriter(stdout, &task.Output)
	cmd.Stderr = io.MultiWriter(stderr, &task.Output)
	// A descendant that inherits the pipes must not hold the foreground tool
	// or the SDK connection open after the shell exits.
	cmd.WaitDelay = time.Second
	if err := cmd.Start(); err != nil {
		task.Output.Close()
		return nil, err
	}
	task.cmd, task.processStarted = cmd, true
	task.cancelFunc = func() {}
	task.Status, task.StartTime = StatusRunning, time.Now()
	m.mu.Lock()
	m.tasks[id] = task
	onComplete := m.onComplete
	m.mu.Unlock()
	go func() {
		err := cmd.Wait()
		if errors.Is(err, exec.ErrWaitDelay) && cmd.ProcessState.Success() {
			err = nil
		}
		task.mu.Lock()
		task.processStarted = false
		task.EndTime = time.Now()
		if err != nil {
			task.Error, task.ExitCode = err.Error(), -1
			var processErr *exec.ExitError
			if errors.As(err, &processErr) {
				task.ExitCode = processErr.ExitCode()
			}
		}
		if task.Status != StatusCancelled {
			task.Status = StatusCompleted
			if err != nil {
				task.Status = StatusFailed
			}
		}
		writeCompletion, success, detached := task.writeCompletion, task.Status == StatusCompleted, task.detached
		task.mu.Unlock()
		reap()
		cleanup()
		task.Output.Close()
		if writeCompletion != nil {
			delta := completeWorkspaceWrites(writeCompletion, success)
			task.mu.Lock()
			task.writeDelta = &delta
			task.mu.Unlock()
		}
		close(task.done)
		if detached && onComplete != nil {
			m.monitorTask(task, onComplete)
		}
	}()
	return task, nil
}

// DetachPreparedShell hands a live foreground command to the task manager.
// Capture the workspace observation under the same lock as process completion.
func (t *Task) DetachPreparedShell(ctx context.Context, timeout time.Duration, detached chan<- struct{}) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.Status != StatusRunning || t.detached || ctx.Err() != nil {
		return false
	}
	t.detached = true
	t.writeCompletion, _ = ctx.Value(writeCompletionKey{}).(WriteCompletion)
	close(detached)
	timer := time.AfterFunc(timeout, t.Cancel)
	go func() {
		<-t.Done()
		timer.Stop()
	}()
	return true
}
