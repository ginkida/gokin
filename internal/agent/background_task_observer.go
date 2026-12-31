package agent

import (
	"context"
	"strings"

	"gokin/internal/client"
	"gokin/internal/hooks"
	"gokin/internal/tasks"
	"gokin/internal/tools"
)

// BackgroundTask identifies an admitted asynchronous invocation. Cancel
// targets this invocation even if the same agent ID is later resumed.
type BackgroundTask struct {
	ID, ParentID, ToolUseID, Description string
	Type                                 AgentType
	Depth                                int
	Cancel                               func()
	Promote                              func() bool
	TaskType                             string
	Done                                 <-chan struct{}
	ReadOutput                           func() tasks.SDKOutputTail
	ReadProgress                         func() TaskProgress
	SummarizeProgress                    func(context.Context, TaskProgress) string
	parentReports                        *backgroundReportInbox
}

// TaskProgress describes the current invocation of a subagent.
type TaskProgress struct {
	TotalTokens int
	ToolUses    int
	LastTool    string
}

func (a *Agent) taskProgress() TaskProgress {
	a.stateMu.RLock()
	defer a.stateMu.RUnlock()
	return TaskProgress{
		TotalTokens: a.usageInputTokens + a.usageOutputTokens,
		ToolUses:    a.runToolUses,
		LastTool:    a.runLastTool,
	}
}

// WithShellBackgroundTaskObserver connects Bash and subagent events to the
// same SDK stream and report inbox.
func WithShellBackgroundTaskObserver(ctx context.Context) context.Context {
	return tools.WithShellTaskObserver(ctx, func(ctx context.Context, task tools.ShellTask) func(tasks.Info) {
		start, _ := ctx.Value(backgroundTaskObserverKey{}).(func(BackgroundTask) func(*AgentResult))
		if start == nil {
			return nil
		}
		finish := start(BackgroundTask{
			ID: task.ID, ToolUseID: task.ToolUseID, Description: task.Description,
			ParentID: client.ObservedAgentID(ctx), Depth: client.ObservedAgentDepth(ctx) + 1,
			Cancel: task.Cancel, Promote: task.Promote, Done: task.Done,
			TaskType: "local_bash", ReadOutput: task.ReadOutput, parentReports: backgroundReportsFromContext(ctx),
		})
		if finish == nil {
			return nil
		}
		return func(info tasks.Info) {
			status := AgentStatusFailed
			switch info.Status {
			case tasks.StatusCompleted.String():
				status = AgentStatusCompleted
			case tasks.StatusCancelled.String():
				status = AgentStatusCancelled
			}
			finish(&AgentResult{Status: status, Output: info.Output, OutputFile: info.OutputFile, Error: info.Error})
		}
	})
}

type backgroundTaskObserverKey struct{}

func WithBackgroundTaskObserver(ctx context.Context, start func(BackgroundTask) func(*AgentResult)) context.Context {
	return context.WithValue(ctx, backgroundTaskObserverKey{}, start)
}

func beginBackgroundTask(ctx context.Context, a *Agent) func(*AgentResult) {
	return beginObservedTask(ctx, a, nil)
}

func beginObservedTask(ctx context.Context, a *Agent, promote func() bool) func(*AgentResult) {
	start, _ := ctx.Value(backgroundTaskObserverKey{}).(func(BackgroundTask) func(*AgentResult))
	toolUseID, _, _ := tools.SDKTaskInvocation(ctx)
	if start == nil || toolUseID == "" || hooks.AgentHookActive(ctx) {
		return nil
	}
	description := strings.TrimSpace(tools.BackgroundTaskDescription(ctx))
	if description == "" {
		description = string(a.Type)
	}
	return start(BackgroundTask{ID: a.ID, ParentID: client.ObservedAgentID(ctx), ToolUseID: toolUseID,
		Description: description, Type: a.Type, Depth: client.ObservedAgentDepth(ctx) + 1, Cancel: a.Cancel,
		Promote: promote, ReadProgress: a.taskProgress, parentReports: backgroundReportsFromContext(ctx),
		SummarizeProgress: func(ctx context.Context, progress TaskProgress) string {
			return a.summarizeTaskProgress(ctx, description, progress)
		}})
}

func (r *Runner) publishBackgroundResult(id string, result *AgentResult, finished func(*AgentResult)) {
	if finished != nil {
		finished(result)
	}
	r.mu.Lock()
	r.results[id] = result
	r.mu.Unlock()
	r.notifyResultReady(id)
}
