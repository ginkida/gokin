package agent

import (
	"context"
	"fmt"
	"sync"

	"gokin/internal/hooks"
	"gokin/internal/logging"
	"gokin/internal/tools"
)

type foregroundTask struct {
	mu       sync.Mutex
	caller   context.Context
	detached chan string
	moved    bool
	finished bool
}

func canPromoteTask(ctx context.Context) bool {
	return ctx != nil && ctx.Value(backgroundTaskObserverKey{}) != nil &&
		tools.HasBackgroundTaskInvocation(ctx) && !hooks.AgentHookActive(ctx)
}

// runForegroundTask keeps the original synchronous contract until the host
// transfers ownership. Cancellation and promotion are serialized at that seam.
func runForegroundTask(ctx context.Context, run func(context.Context, *foregroundTask) (string, error)) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	task := &foregroundTask{caller: ctx, detached: make(chan string, 1)}
	worker, cancel := context.WithCancelCause(context.WithoutCancel(ctx))
	stopRelay := context.AfterFunc(ctx, func() {
		task.mu.Lock()
		defer task.mu.Unlock()
		if !task.moved {
			cancel(context.Cause(ctx))
		}
	})
	type outcome struct {
		id  string
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		defer stopRelay()
		defer cancel(nil)
		defer func() {
			if value := recover(); value != nil {
				logging.Warn("SDK foreground task setup panicked", "panic", value, "stack", logging.PanicStack())
				done <- outcome{err: fmt.Errorf("agent task setup panicked")}
			}
		}()
		id, err := run(worker, task)
		done <- outcome{id, err}
	}()
	select {
	case id := <-task.detached:
		return id, tools.ErrTaskBackgrounded
	case result := <-done:
		select {
		case id := <-task.detached:
			return id, tools.ErrTaskBackgrounded
		default:
			return result.id, result.err
		}
	}
}

func (t *foregroundTask) promote(id string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.finished || t.moved || t.caller.Err() != nil {
		return false
	}
	t.moved = true
	t.detached <- id
	return true
}

func (t *foregroundTask) publish(ctx context.Context, a *Agent) func(*AgentResult) {
	if t == nil {
		return nil
	}
	finished := beginObservedTask(ctx, a, func() bool { return t.promote(a.ID) })
	return func(result *AgentResult) {
		t.mu.Lock()
		t.finished = true
		t.mu.Unlock()
		if finished != nil {
			finished(result)
		}
	}
}
