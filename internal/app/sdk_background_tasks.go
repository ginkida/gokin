package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"sync"
	"time"

	"gokin/internal/agent"
	"gokin/internal/hooks"
	"gokin/internal/lifecycle"
	"gokin/internal/logging"
	"gokin/internal/tasks"
)

type sdkBackgroundStreamKey struct{}

// ContextWithSDKBackgroundTasks binds controls to the same tasks as SDK turns.
func ContextWithSDKBackgroundTasks(ctx context.Context, stream *HeadlessStreamState) context.Context {
	return context.WithValue(ctx, sdkBackgroundStreamKey{}, stream)
}

// WriteSDKBackgroundTaskSnapshot follows a successful repeated initialize.
func (s *HeadlessStreamState) WriteSDKBackgroundTaskSnapshot(out io.Writer, sessionID string) error {
	presenter := newSDKJSONPresenter(out, sessionID, false, false)
	s.background.mu.Lock()
	defer s.background.mu.Unlock()
	s.background.emitSnapshot(presenter.emitTask)
	return presenter.Err()
}

type sdkBackgroundTasks struct {
	mu               sync.Mutex
	tasks            map[string]*sdkBackgroundTask
	lastRun          int64
	outputs          map[sdkShellOutputKey]tasks.SDKOutputTail
	outputOrder      []sdkShellOutputKey
	summaries        bool
	backgroundAgents sync.Map // agent ID -> current background run
	trace            *lifecycle.Trace
}

type sdkBackgroundTask struct {
	agent.BackgroundTask
	runID        string
	sessionID    string
	backgrounded bool
	emit         func(map[string]any)
	started      time.Time
	progress     *time.Timer
	summary      sdkProgressSummary
}

const sdkTaskProgressInterval = 5 * time.Second

func (s *sdkBackgroundTasks) start(sessionID string, task agent.BackgroundTask, emit func(map[string]any), deliver func(*sdkBackgroundTask, string, *agent.AgentResult) func(), saveOutput func(string, string, tasks.SDKOutputTail) error) func(*agent.AgentResult) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	s.lastRun = max(s.lastRun+1, now.UnixNano())
	if task.TaskType == "" {
		task.TaskType = "local_agent"
	}
	run := &sdkBackgroundTask{BackgroundTask: task, runID: fmt.Sprintf("%019d", s.lastRun), sessionID: sessionID,
		backgrounded: task.Promote == nil, emit: emit, started: now}
	if s.tasks == nil {
		s.tasks = make(map[string]*sdkBackgroundTask)
	}
	s.tasks[task.ID] = run
	message := run.frame("task_started")
	message["description"] = task.Description
	message["task_type"], message["is_backgrounded"] = task.TaskType, run.backgrounded
	if task.TaskType == "local_agent" {
		message["spawn_depth"] = task.Depth
	}
	if task.ParentID != "" {
		message["parent_task_id"] = task.ParentID
	}
	emit(message)
	if run.backgrounded {
		s.trackBackgroundAgent(run)
		s.emitSnapshot(emit)
	} else if run.TaskType == "local_agent" {
		s.backgroundAgents.Delete(run.ID)
	}
	s.scheduleProgress(run)
	return func(result *agent.AgentResult) {
		s.finish(run, result, emit, deliver, saveOutput)
	}
}

func (s *sdkBackgroundTasks) finish(run *sdkBackgroundTask, result *agent.AgentResult, emit func(map[string]any), deliver func(*sdkBackgroundTask, string, *agent.AgentResult) func(), saveOutput func(string, string, tasks.SDKOutputTail) error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tasks[run.ID] != run {
		return
	}
	if run.progress != nil {
		run.progress.Stop()
	}
	run.summary.stop()
	if run.ReadOutput != nil {
		output := s.rememberShellOutput(run)
		if saveOutput != nil {
			if err := saveOutput(run.sessionID, run.ID, output); err != nil {
				logging.Warn("persist SDK shell output", "task_id", run.ID, "error", err)
			}
		}
	}
	patch := map[string]any{"end_time": time.Now().UnixMilli()}
	status := "completed"
	switch result.Status {
	case agent.AgentStatusCompleted:
		patch["status"] = "completed"
	case agent.AgentStatusCancelled:
		status, patch["status"] = "stopped", "killed"
	default:
		status, patch["status"] = "failed", "failed"
		if result.Error != "" {
			patch["error"] = result.Error
		}
	}
	var dispatch func()
	if run.backgrounded && deliver != nil {
		dispatch = deliver(run, status, result)
	}
	update := run.frame("task_updated")
	delete(update, "tool_use_id")
	update["patch"] = patch
	emit(update)
	delete(s.tasks, run.ID)
	s.backgroundAgents.CompareAndDelete(run.ID, run)
	if !run.backgrounded {
		return
	}
	notification := run.frame("task_notification")
	notification["status"] = status
	notification["summary"] = run.Description
	notification["output_file"] = result.OutputFile
	emit(notification)
	s.emitSnapshot(emit)
	if dispatch != nil {
		dispatch()
	}
}

func (s *sdkBackgroundTasks) trackBackgroundAgent(run *sdkBackgroundTask) {
	if run.TaskType == "local_agent" {
		s.backgroundAgents.Store(run.ID, run)
	}
}

func (s *sdkBackgroundTasks) isBackgroundAgent(id string) bool {
	_, ok := s.backgroundAgents.Load(id)
	return ok
}

func (t *sdkBackgroundTask) frame(subtype string) map[string]any {
	return map[string]any{"type": "system", "subtype": subtype, "task_id": t.ID, "run_id": t.runID, "tool_use_id": t.ToolUseID}
}

// Caller holds mu, which also serializes progress with task lifecycle events.
func (s *sdkBackgroundTasks) scheduleProgress(run *sdkBackgroundTask) {
	if run.progress != nil || (run.ReadProgress == nil && (run.TaskType != "local_bash" || !run.backgrounded)) {
		return
	}
	run.progress = time.AfterFunc(sdkTaskProgressInterval, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.tasks[run.ID] != run {
			return
		}
		progress := agent.TaskProgress{}
		if run.ReadProgress != nil {
			progress = run.ReadProgress()
		}
		frame := run.frame("task_progress")
		frame["description"] = run.Description
		frame["usage"] = map[string]any{
			"total_tokens": progress.TotalTokens,
			"tool_uses":    progress.ToolUses,
			"duration_ms":  time.Since(run.started).Milliseconds(),
		}
		if run.TaskType == "local_agent" {
			frame["subagent_type"] = hooks.ClaudeAgentType(string(run.Type))
		}
		if progress.LastTool != "" {
			frame["last_tool_name"] = progress.LastTool
		}
		if s.summaries && run.summary.text != "" {
			frame["summary"] = run.summary.text
		}
		run.emit(frame)
		s.requestProgressSummary(run, progress)
		run.progress.Reset(sdkTaskProgressInterval)
	})
}

// emitSnapshot runs under the same lock as task transitions.
func (s *sdkBackgroundTasks) emitSnapshot(emit func(map[string]any)) {
	ids := make([]string, 0, len(s.tasks))
	for id, task := range s.tasks {
		if task.backgrounded {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	tasks := make([]any, 0, len(ids))
	for _, id := range ids {
		run := s.tasks[id]
		task := map[string]any{"task_id": run.ID, "run_id": run.runID, "task_type": run.TaskType, "description": run.Description}
		if run.TaskType == "local_agent" {
			task["subagent_type"] = hooks.ClaudeAgentType(string(run.Type))
		}
		if run.ParentID != "" {
			task["parent_task_id"] = run.ParentID
		}
		tasks = append(tasks, task)
	}
	emit(map[string]any{"type": "system", "subtype": "background_tasks_changed", "tasks": tasks})
}

func (s *sdkBackgroundTasks) stopShells(ctx context.Context) error {
	s.mu.Lock()
	var shells []*sdkBackgroundTask
	for _, task := range s.tasks {
		if task.Done != nil {
			shells = append(shells, task)
		}
	}
	s.mu.Unlock()
	for _, task := range shells {
		task.Cancel()
	}
	for _, task := range shells {
		select {
		case <-task.Done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func stopSDKBackgroundTask(ctx context.Context, rawID json.RawMessage) (map[string]any, error) {
	var id string
	if err := json.Unmarshal(rawID, &id); err != nil || id == "" {
		return nil, fmt.Errorf("stop_task requires a task_id")
	}
	stream, _ := ctx.Value(sdkBackgroundStreamKey{}).(*HeadlessStreamState)
	if stream == nil {
		return nil, fmt.Errorf("stop_task requires a streaming SDK connection")
	}
	stream.background.mu.Lock()
	task := stream.background.tasks[id]
	if task != nil && !task.backgrounded {
		task = nil
	}
	stream.background.mu.Unlock()
	if task != nil {
		task.Cancel()
	}
	return map[string]any{}, nil
}

func backgroundSDKTasks(ctx context.Context, rawID json.RawMessage) (map[string]any, error) {
	stream, _ := ctx.Value(sdkBackgroundStreamKey{}).(*HeadlessStreamState)
	if stream == nil || os.Getenv("CLAUDE_CODE_DISABLE_BACKGROUND_TASKS") == "1" {
		return nil, fmt.Errorf("background tasks are disabled for this connection")
	}
	var id *string
	if len(rawID) != 0 {
		if err := json.Unmarshal(rawID, &id); err != nil || id == nil {
			return nil, fmt.Errorf("background_tasks requires a string tool_use_id")
		}
	}
	tasks := &stream.background
	tasks.mu.Lock()
	defer tasks.mu.Unlock()
	backgrounded := id == nil
	for _, task := range tasks.tasks {
		if task.backgrounded || (id != nil && task.ToolUseID != *id) || !task.Promote() {
			continue
		}
		task.backgrounded, backgrounded = true, true
		tasks.trackBackgroundAgent(task)
		update := task.frame("task_updated")
		delete(update, "tool_use_id")
		update["patch"] = map[string]any{"is_backgrounded": true}
		task.emit(update)
		tasks.emitSnapshot(task.emit)
		tasks.scheduleProgress(task)
	}
	return map[string]any{"backgrounded": backgrounded}, nil
}
