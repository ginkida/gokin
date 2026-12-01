package app

import (
	"context"
	"fmt"
	"path/filepath"

	appcontext "gokin/internal/context"
	"gokin/internal/logging"
	"gokin/internal/mcp"
	"gokin/internal/tools"
)

func (a *App) configureMCPTasks(manager *mcp.Manager) {
	if manager == nil || manager.TaskRuntime() != nil {
		return
	}
	dir, err := appcontext.GetConfigDir()
	if err != nil {
		return
	}
	lifetime := a.ctx
	if lifetime == nil {
		lifetime = context.Background()
	}
	err = manager.ConfigureTasks(lifetime, filepath.Join(dir, "mcp_tasks"), func(ctx context.Context) (string, bool) {
		if tools.IsHeadlessInvocation(ctx) || !a.hasProgram() {
			return "", false
		}
		a.mu.Lock()
		disabled := a.headlessDirect || a.headlessRunActive || a.shuttingDown
		a.mu.Unlock()
		if disabled {
			return "", false
		}
		if lineage, ok := conversationLineageFromContext(ctx); ok {
			if !a.conversationLineageMatches(lineage) {
				return "", false
			}
			return lineage.sessionID, true
		}
		lineage := a.captureConversationLineage()
		return lineage.sessionID, lineage.sessionID != ""
	}, func(info tools.RemoteTaskInfo) {
		// Server result data goes through task_output's normal redaction/hook
		// pipeline. Wake-ups contain identifiers and status, never raw output.
		message := fmt.Sprintf("MCP task %s reached %s. Inspect its result with task_output before drawing conclusions.", info.ID, info.Status)
		if a.executor != nil {
			a.executor.AddPendingNotification(message)
		}
		a.goalBackgroundCompleted("mcp:"+info.ID, message)
	})
	if err != nil {
		logging.Warn("MCP task monitoring unavailable", "error", err)
		return
	}
	runtime := manager.TaskRuntime()
	if a.registry != nil {
		if tool, ok := a.registry.Get("task_output"); ok {
			if output, ok := tool.(*tools.TaskOutputTool); ok {
				output.SetRemoteRunner(runtime)
			}
		}
		if tool, ok := a.registry.Get("task_stop"); ok {
			if stop, ok := tool.(*tools.TaskStopTool); ok {
				stop.SetRemoteRunner(runtime)
			}
		}
	}
}

func (a *App) GetRemoteTaskRunner() tools.RemoteTaskRunner {
	a.mu.Lock()
	manager := a.mcpManager
	disabled := a.headlessDirect || a.headlessRunActive
	a.mu.Unlock()
	if manager == nil || disabled {
		return nil
	}
	runtime := manager.TaskRuntime()
	if runtime == nil {
		return nil
	}
	return runtime
}

func (a *App) resumeMCPTasks() {
	if !a.hasProgram() {
		return
	}
	runner := a.GetRemoteTaskRunner()
	if runtime, ok := runner.(*mcp.TaskRuntime); ok {
		owner := a.captureConversationLineage().sessionID
		if owner != "" {
			if err := runtime.Resume(owner); err != nil {
				logging.Warn("MCP tasks could not be restored", "error", err)
			}
		}
	}
}
