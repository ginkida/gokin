package app

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	appcontext "gokin/internal/context"
	"gokin/internal/hooks"
	"gokin/internal/logging"
	"gokin/internal/repl"
	"gokin/internal/tools"
	"gokin/internal/ui"
)

// agentPresenter is WHERE agent output goes — the TUI program in interactive
// mode, stdout in headless mode. It owns ONLY presentation. Everything else
// the execution handler does — heartbeat, token estimation, response
// metadata, journal events, recovery snapshots, plan-step effects — is
// shared bookkeeping that lives in buildExecutionHandler regardless of the
// presenter, so the two modes can never drift apart again (pre-unification,
// the headless handler was a hand-maintained ~80% copy of the builder's).
type agentPresenter interface {
	StreamText(text string)
	StreamThinking(text string)
	// StreamTokenEstimate fires every ~500 streamed chars with the running
	// output-token estimate.
	StreamTokenEstimate(estimatedTokens int)
	ToolStart(name string, args map[string]any)
	ToolEnd(name string, args map[string]any, result tools.ToolResult)
	ToolProgress(name string, elapsed time.Duration, currentStep string)
	ToolDetailedProgress(name string, progress float64, currentStep string)
	ToolError(err error)
	Warning(warning string)
	InlineDiff(filePath, oldText, newText string)
	LoopIteration(iteration, toolsUsed int)
	TokenUsage(inputTokens, maxTokens int, percentUsed float64)
	FilePeek(filePath, title, content, action string)
	MemoryNotify(message string)
	// SubAgentActivity mirrors Runner.onSubAgentActivity: lifecycle
	// (start/complete/failed) and tool events (tool_start/tool_end) of
	// spawned sub-agents. On tool_end, success + summary carry the tool's
	// outcome so the UI can render a meaningful result line.
	SubAgentActivity(agentID, agentType, prompt, toolName string, args map[string]any, status string, success bool, summary string)
}

// currentPresenter returns the active presenter (never nil — defaults to the
// TUI presenter installed by the builder).
func (a *App) currentPresenter() agentPresenter {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.presenter == nil {
		return &tuiPresenter{app: a}
	}
	return a.presenter
}

// setPresenter swaps WHERE agent output goes. RunHeadless swaps in the
// stdout presenter; the execution handler itself is built once by the
// builder and never replaced — bookkeeping must not depend on the mode.
func (a *App) setPresenter(p agentPresenter) {
	a.mu.Lock()
	a.presenter = p
	a.mu.Unlock()
}

// buildExecutionHandler assembles the executor's ExecutionHandler from the
// SHARED bookkeeping (identical in every mode) plus the SWAPPABLE presenter
// (resolved per event via currentPresenter). projectMemory is owned by the
// builder; passed in so the memory-notify reload keeps working without App
// growing a field for it.
func (a *App) buildExecutionHandler(projectMemory *appcontext.ProjectMemory) *tools.ExecutionHandler {
	// Per-event indirection: each callback resolves the presenter at call
	// time so a headless swap takes effect mid-flight and there is exactly
	// ONE handler for the executor's lifetime.
	present := func() agentPresenter { return a.currentPresenter() }
	return &tools.ExecutionHandler{
		OnText: func(text string) {
			a.touchStepHeartbeat()
			present().StreamText(text)

			// Track streamed text for token estimation
			a.mu.Lock()
			a.streamedChars += len(text)
			chars := a.streamedChars
			// Use content-aware estimation (code/JSON/prose heuristics)
			a.streamedEstimatedTokens += appcontext.EstimateTokens(text)
			estimatedTokens := a.streamedEstimatedTokens
			a.mu.Unlock()

			// Estimated token update every ~500 chars (~125 tokens) for smoother UI
			if chars/500 > (chars-len(text))/500 {
				present().StreamTokenEstimate(estimatedTokens)
			}
		},
		OnThinking: func(text string) {
			a.touchStepHeartbeat()
			logging.Debug("OnThinking callback fired", "text_length", len(text), "text_preview", text[:min(len(text), 80)])
			present().StreamThinking(text)
		},
		OnToolStart: func(name string, args map[string]any) {
			a.touchStepHeartbeat()
			// Track tools used for response metadata
			a.mu.Lock()
			a.responseToolsUsed = append(a.responseToolsUsed, name)
			a.currentToolContext = toolContextSummary(name, args)
			a.mu.Unlock()

			// Record tool usage for pattern learning
			a.recordToolUsage(name)

			// Session memory: track tool call for extraction threshold
			if a.sessionMemory != nil {
				a.sessionMemory.RecordToolCall()
			}

			present().ToolStart(name, args)
			a.journalEvent("tool_start", map[string]any{
				"tool": name,
				"args": args,
			})
			a.saveRecoverySnapshot()

			// Record side effects for active plan step (idempotency guard).
			if !tools.IsReadOnlyForPlanMode(name) && a.planManager != nil && a.planManager.IsExecuting() {
				if p := a.planManager.GetCurrentPlan(); p != nil {
					stepID := a.planManager.GetCurrentStepID()
					if stepID > 0 {
						a.captureStepRollbackFromToolArgs(p, stepID, name, args)
						p.RecordStepEffect(stepID, name, args)
						_ = a.saveCurrentPlanWithVisibility("foreground tool start")
					}
				}
			}
		},
		OnToolEnd: func(name string, args map[string]any, result tools.ToolResult) {
			a.touchStepHeartbeat()
			a.mu.Lock()
			a.currentToolContext = ""
			a.mu.Unlock()

			if result.HookUpdatedInput != nil {
				args = result.HookUpdatedInput
			}
			a.recordResponseTouchedPaths(name, args, result)
			a.recordResponseCommand(name, args, result)
			a.recordResponseEvidence(name, args, result)

			// Live todo checklist: flip items the instant the todo tool runs,
			// instead of only at end-of-turn finalization.
			if name == "todo" && result.Success {
				a.emitTodoUpdate()
			}

			present().ToolEnd(name, args, result)
			details := map[string]any{
				"tool":    name,
				"success": result.Success,
			}
			if name == "repl_exec" {
				if operations := replOperationsForJournal(result.Data); len(operations) > 0 {
					details["repl_operations"] = operations
				}
				if refreshes := replFileIndexRefreshesForJournal(result.Data); refreshes > 0 {
					details["repl_file_index_refreshes"] = refreshes
				}
			}
			a.journalEvent("tool_end", details)

			// Refresh token count after each tool completes (context grew).
			// safeGo, not raw go: refreshTokenCount makes a count_tokens API call
			// with no internal recover — a panic on a raw goroutine crashes the CLI.
			a.safeGo("refresh-token-count", a.refreshTokenCount)
		},
		OnToolPolicyBlocked: func(name string, block tools.PolicyBlock) {
			if block.Kind == tools.PolicyBlockPermission || block.Kind == tools.PolicyBlockPlan {
				a.mu.Lock()
				a.responsePermissionDenied = true
				a.mu.Unlock()
			}
			// Interactive execution keeps its existing recoverable UX. During a
			// headless invocation, however, a model's later prose must not turn a
			// refused action into process exit 0.
			a.recordHeadlessPolicyFailure(name, block)
		},
		OnToolProgress: func(name string, elapsed time.Duration) {
			a.touchStepHeartbeat()
			a.mu.Lock()
			ctx := a.currentToolContext
			a.mu.Unlock()
			present().ToolProgress(name, elapsed, ctx)
		},
		OnToolDetailedProgress: func(name string, progress float64, currentStep string) {
			a.touchStepHeartbeat()
			// Rich progress from within tools — update both context and UI
			if currentStep != "" {
				a.mu.Lock()
				a.currentToolContext = currentStep
				a.mu.Unlock()
			}
			present().ToolDetailedProgress(name, progress, currentStep)
		},
		OnError: func(err error) {
			a.journalEvent("tool_error", map[string]any{
				"error": err.Error(),
			})
			present().ToolError(err)
		},
		OnToolBudgetExhausted: a.noteToolBudgetExhausted,
		OnWarning: func(warning string) {
			a.touchStepHeartbeat()
			if warning == "" {
				return
			}
			present().Warning(warning)
		},
		OnRetrySafetyEvent: func(event tools.RetrySafetyEvent) {
			a.journalEvent("retry_safety", map[string]any{
				"kind":                  string(event.Kind),
				"tool":                  event.Tool,
				"call_id":               event.CallID,
				"reason":                event.Reason,
				"remaining_checkpoints": event.Remaining,
			})
		},
		OnInlineDiff: func(filePath, oldText, newText string) {
			present().InlineDiff(filePath, oldText, newText)
		},
		OnLoopIteration: func(iteration int, toolsUsed int) {
			present().LoopIteration(iteration, toolsUsed)
			// Refresh token display between executor rounds so the bar stays current
			a.sendTokenUsageUpdate()
		},
		OnTokenUpdate: func(inputTokens, outputTokens int) {
			// Use input tokens only for context bar — output tokens from this turn
			// become input tokens on the next turn, but the context manager tracks
			// the actual accumulated context more accurately via UpdateTokenCount.
			if inputTokens <= 0 {
				return
			}
			if a.contextManager != nil {
				a.contextManager.ObserveAPIUsage(inputTokens, outputTokens)
			}
			maxTokens := 0
			if a.contextManager != nil {
				if usage := a.contextManager.GetTokenUsage(); usage != nil {
					maxTokens = usage.MaxTokens
				}
			}
			var pct float64
			if maxTokens > 0 {
				pct = float64(inputTokens) / float64(maxTokens)
			}
			present().TokenUsage(inputTokens, maxTokens, pct)
		},
		OnFilePeek: func(filePath, title, content, action string) {
			present().FilePeek(filePath, title, content, action)
		},
		OnMemoryNotify: func(action, summary string) {
			if projectMemory != nil {
				if err := projectMemory.Reload(); err != nil {
					logging.Debug("failed to reload project memory after memory update", "error", err)
				}
			}
			if a.promptBuilder != nil {
				a.promptBuilder.Invalidate()
			}
			msg := "Memory " + action
			if summary != "" {
				if runes := []rune(summary); len(runes) > 50 {
					summary = string(runes[:47]) + "..."
				}
				msg += ": " + summary
			}
			present().MemoryNotify(msg)
		},
		OnSteerLeftover: func(messages []string) {
			type queuedSteer struct {
				message  string
				position int
			}
			queued := make([]queuedSteer, 0, len(messages))
			rejected := make([]int, 0)

			// Make delivery all-or-nothing relative to explicit cancellation.
			// CancelProcessing takes the same a.mu before setting the drop flag,
			// then drains pending after release. It therefore either suppresses
			// this entire batch or drains every item in it; no later callback can
			// append behind the authoritative drain.
			a.mu.Lock()
			if a.dropSteerLeftovers {
				a.mu.Unlock()
				logging.Debug("discarded steer leftovers owned by cancelled turn", "count", len(messages))
				return
			}
			// The current turn still owns processing=true here. Put late steers
			// directly into the normal pending FIFO; the message-processor defer
			// dispatches them after it clears processing. Calling handleSubmit
			// here would try to steer them back into the loop that just closed.
			for _, message := range messages {
				pos, ok := a.enqueuePending(message)
				if !ok {
					rejected = append(rejected, pos)
					continue
				}
				queued = append(queued, queuedSteer{message: message, position: pos})
			}
			a.mu.Unlock()

			for _, item := range queued {
				a.journalEvent("request_queued", map[string]any{
					"message_preview": previewForJournal(item.message),
					"queue_position":  item.position,
					"source":          "late_steer",
				})
			}
			// Accepted leftovers need no intermediate count send: immediately
			// after this callback, the shared foreground finalizer publishes the
			// authoritative remaining count while dispatching the FIFO head. Keep
			// rejection feedback because that input was not retained anywhere.
			for _, pos := range rejected {
				a.safeSendToProgram(ui.StatusUpdateMsg{
					Type:    ui.StatusRetry,
					Message: fmt.Sprintf("Queue full (%d waiting) — late follow-up not queued", pos),
				})
			}
		},
	}
}

const (
	maxJournalREPLOperations     = 64
	maxJournalREPLOperationCount = 1_000_000
)

// replOperationsForJournal keeps only bounded execution metadata emitted by
// the REPL worker. Cell code, arguments, stdout, and values remain
// outside the tool_end event: evals need to know which efficient primitive ran,
// not what repository content it processed.
func replOperationsForJournal(data any) map[string]int {
	source := replResultOperations(data)
	if len(source) == 0 {
		return nil
	}

	names := make([]string, 0, len(source))
	for name, count := range source {
		if count > 0 && len(name) > 0 && len(name) <= 64 && isREPLOperationName(name) {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	if len(names) > maxJournalREPLOperations {
		names = names[:maxJournalREPLOperations]
	}
	operations := make(map[string]int, len(names))
	for _, name := range names {
		count := source[name]
		if count > maxJournalREPLOperationCount {
			count = maxJournalREPLOperationCount
		}
		operations[name] = count
	}
	return operations
}

// replResultOperations and replResultFileIndexRefreshes accept BOTH the typed
// result a tool returns and the generic JSON shape the executor's secret
// redactor leaves behind. Step 11 of doExecuteTool runs result.Data through
// RedactAny, which JSON round-trips every struct into map[string]any BEFORE
// OnToolEnd observes it — so a type switch over repl.Result alone silently
// journaled nothing in the real app while unit tests over a synthetic typed
// value passed. Read the runtime shape, not the one the producer sent.
func replResultOperations(data any) map[string]int {
	switch value := data.(type) {
	case repl.Result:
		return value.Operations
	case *repl.Result:
		if value != nil {
			return value.Operations
		}
	case map[string]any:
		raw, ok := value["operations"].(map[string]any)
		if !ok {
			return nil
		}
		counts := make(map[string]int, len(raw))
		for name, encoded := range raw {
			if count, ok := journalCountValue(encoded); ok {
				counts[name] = count
			}
		}
		return counts
	}
	return nil
}

func replResultFileIndexRefreshes(data any) int {
	switch value := data.(type) {
	case repl.Result:
		return value.FileIndexRefreshes
	case *repl.Result:
		if value != nil {
			return value.FileIndexRefreshes
		}
	case map[string]any:
		if count, ok := journalCountValue(value["file_index_refreshes"]); ok {
			return count
		}
	}
	return 0
}

// journalCountValue accepts only whole, in-range numbers. A JSON round-trip
// produces float64; the integer cases keep a directly-passed typed result
// working. Anything else (string, bool, fraction, overflow) is not a count.
func journalCountValue(value any) (int, bool) {
	switch typed := value.(type) {
	case float64:
		if typed != math.Trunc(typed) || typed < math.MinInt32 || typed > math.MaxInt32 {
			return 0, false
		}
		return int(typed), true
	case int:
		return typed, true
	case int64:
		if typed < math.MinInt32 || typed > math.MaxInt32 {
			return 0, false
		}
		return int(typed), true
	default:
		return 0, false
	}
}

func replFileIndexRefreshesForJournal(data any) int {
	refreshes := replResultFileIndexRefreshes(data)
	if refreshes <= 0 {
		return 0
	}
	if refreshes > maxJournalREPLOperationCount {
		return maxJournalREPLOperationCount
	}
	return refreshes
}

func isREPLOperationName(name string) bool {
	for _, r := range name {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '_' {
			return false
		}
	}
	return true
}

// tuiPresenter routes agent output to the Bubble Tea program. Every send goes
// through safeSendToProgram (nil-program + shutdown safe); the explicit
// program-nil checks avoid building messages nobody will receive.
type tuiPresenter struct {
	app *App
}

func (p *tuiPresenter) StreamText(text string) {
	if p.app.hasProgram() {
		p.app.safeSendToProgram(ui.StreamTextMsg(text))
	}
}

func (p *tuiPresenter) StreamThinking(text string) {
	if p.app.hasProgram() {
		p.app.safeSendToProgram(ui.StreamThinkingMsg(text))
	}
}

func (p *tuiPresenter) StreamTokenEstimate(estimatedTokens int) {
	if p.app.hasProgram() {
		if p.app.contextManager != nil {
			p.app.contextManager.ObserveOutputEstimate(estimatedTokens)
		}
		p.app.safeSendToProgram(ui.StreamTokenUpdateMsg{
			EstimatedOutputTokens: estimatedTokens,
		})
	}
}

func (p *tuiPresenter) ToolStart(name string, args map[string]any) {
	if p.app.hasProgram() {
		p.app.safeSendToProgram(ui.ToolCallMsg{Name: name, Args: args})
	}
}

func (p *tuiPresenter) ToolEnd(name string, args map[string]any, result tools.ToolResult) {
	if p.app.hasProgram() {
		msg := ui.ToolResultMsg{
			Name:    name,
			Args:    args,
			Content: result.Content,
			Failed:  !result.Success,
			Error:   result.Error,
		}
		// Display-diff payload from the edit tool (ToolResult.Data): rendered
		// Claude-Code-style by the UI. Defensive assertions — Data shape is
		// tool-controlled and absent for every other tool.
		if d, ok := result.Data.(map[string]any); ok {
			if s, ok := d["display_diff"].(string); ok {
				msg.Diff = s
			}
			if n, ok := d["diff_added"].(int); ok {
				msg.DiffAdded = n
			}
			if n, ok := d["diff_removed"].(int); ok {
				msg.DiffRemoved = n
			}
		}
		p.app.safeSendToProgram(msg)
	}
}

func (p *tuiPresenter) ToolProgress(name string, elapsed time.Duration, currentStep string) {
	if p.app.hasProgram() {
		p.app.safeSendToProgram(ui.ToolProgressMsg{Name: name, Elapsed: elapsed, Progress: -1, CurrentStep: currentStep})
	}
}

func (p *tuiPresenter) ToolDetailedProgress(name string, progress float64, currentStep string) {
	if p.app.hasProgram() {
		p.app.safeSendToProgram(ui.ToolProgressMsg{
			Name:        name,
			Progress:    progress,
			CurrentStep: currentStep,
		})
	}
}

func (p *tuiPresenter) ToolError(err error) {
	if p.app.hasProgram() {
		p.app.safeSendToProgram(ui.ErrorMsg(err))
	}
}

func (p *tuiPresenter) Warning(warning string) {
	if !p.app.hasProgram() {
		return
	}

	details := map[string]any{}
	lower := strings.ToLower(warning)
	switch {
	case strings.Contains(lower, "loop guard"), strings.Contains(lower, "model may be looping"):
		details["tag"] = "loop-guard"
	case strings.Contains(lower, "tool budget"):
		// Budget fires can repeat across iterations if the model keeps
		// producing tool calls after the hint. Tagging collapses
		// the N toasts into one that updates in place.
		details["tag"] = "tool-budget"
	}

	p.app.safeSendToProgram(ui.StatusUpdateMsg{
		Type:    ui.StatusWarning,
		Message: warning,
		Details: details,
	})
}

// The interactive ToolEnd carries the numbered diff computed from the file.
// Echoing the raw search and replacement here duplicated that diff and could
// misrepresent regex replacements. Structured stream consumers retain it.
func (p *tuiPresenter) InlineDiff(string, string, string) {}

func (p *tuiPresenter) LoopIteration(iteration, toolsUsed int) {
	if p.app.hasProgram() {
		p.app.safeSendToProgram(ui.LoopIterationMsg{
			Iteration: iteration,
			ToolsUsed: toolsUsed,
		})
	}
}

func (p *tuiPresenter) TokenUsage(inputTokens, maxTokens int, percentUsed float64) {
	if p.app.hasProgram() {
		outputTokens := 0
		isEstimate := false
		if p.app.contextManager != nil {
			if usage := p.app.contextManager.GetTokenUsage(); usage != nil {
				outputTokens = usage.OutputTokens
				isEstimate = usage.IsEstimate
			}
		}
		p.app.safeSendToProgram(ui.TokenUsageMsg{
			Tokens:       inputTokens,
			OutputTokens: outputTokens,
			MaxTokens:    maxTokens,
			PercentUsed:  percentUsed,
			NearLimit:    percentUsed > 0.8,
			IsEstimate:   isEstimate,
		})
	}
}

func (p *tuiPresenter) FilePeek(filePath, title, content, action string) {
	if p.app.hasProgram() {
		p.app.safeSendToProgram(ui.FilePeekMsg{
			FilePath: filePath,
			Title:    title,
			Content:  content,
			Action:   action,
		})
	}
}

func (p *tuiPresenter) MemoryNotify(message string) {
	if p.app.hasProgram() {
		p.app.safeSendToProgram(ui.LearningInsightMsg{Message: message})
	}
}

// deliverUnstreamedResponse presents response text that no streaming path
// delivered this turn. Direct-executor turns stream live via OnText (which
// bumps streamedChars); minimal-history router strategies (sub-agent,
// coordinated) return the final text as a plain string with streamedChars
// still 0 — pre-unification that text was silently dropped. Idempotent:
// delivering counts the chars, so a second call is a no-op.
func (a *App) deliverUnstreamedResponse(response string) {
	if strings.TrimSpace(response) == "" {
		return
	}
	a.mu.Lock()
	streamed := a.streamedChars
	if streamed == 0 {
		a.streamedChars += len(response)
		a.streamedEstimatedTokens += appcontext.EstimateTokens(response)
	}
	a.mu.Unlock()
	if streamed > 0 {
		return
	}
	a.currentPresenter().StreamText(response)
}

// subAgentCompletionSummary builds a one-line gist of a finished BACKGROUND
// agent's result for the completion toast — the LAST meaningful line of its
// output (the conclusion sits at the end), or the error on failure. A background
// agent's output isn't shown inline (it goes to the file / /tasks), so this is
// the only at-a-glance view of what it produced; foreground agents stream/deliver
// their answer, so this is deliberately only wired into the background path.
// Returns "" when there's nothing meaningful to show.
func subAgentCompletionSummary(output, errMsg string, failed bool, maxRunes int) string {
	text := output
	if failed && strings.TrimSpace(errMsg) != "" {
		text = errMsg
	}
	var last string
	for line := range strings.SplitSeq(text, "\n") {
		if t := strings.TrimSpace(line); t != "" {
			last = t
		}
	}
	if last == "" || maxRunes <= 0 {
		return ""
	}
	if runes := []rune(last); len(runes) > maxRunes {
		if maxRunes == 1 {
			return "…"
		}
		return string(runes[:maxRunes-1]) + "…"
	}
	return last
}

// handleSubAgentActivity is the unified sink for sub-agent events: journal
// bookkeeping (tool events carry agent_id so eval scoring and post-mortems
// see sub-agent work — pre-unification the journal was BLIND to it) plus the
// active presenter. Wired to Runner.SetOnSubAgentActivity by the builder.
func (a *App) handleSubAgentActivity(agentID, agentType, prompt, toolName string, args map[string]any, status string, success bool, summary string) {
	switch status {
	case "tool_start":
		// Round 6: delegated plan steps (Plan.DelegateSteps, the DEFAULT)
		// run their step's actual work through a spawned sub-agent, so ITS
		// tool activity — not the foreground executor's — is the only
		// signal that the step is making progress. Before this, ONLY the
		// foreground executor's OnToolStart (buildExecutionHandler) touched
		// the heartbeat, so any delegated step whose sub-agent worked for
		// longer than the old fixed 3m watchdog (well under the model-round
		// budget) was falsely flagged "stuck" by the plan watchdog,
		// which pauses the WHOLE plan and cancels the step's context
		// mid-work.
		a.touchStepHeartbeat()
		// Record side effects for the active plan step (idempotency guard
		// + rollback snapshot) — but ONLY when exactly one delegated step
		// is in flight. Delegated steps can run in PARALLEL (2+ ready
		// steps, message_processor.go's non-safe-mode branch), in which
		// case planManager.GetCurrentStepID() is ambiguous — it reflects
		// whichever step goroutine most recently called SetCurrentStepID,
		// not necessarily the step this sub-agent's activity belongs to.
		// Attributing to the wrong step would corrupt RunLedger/rollback
		// data, which is worse than the current no-op — so this degrades
		// gracefully (same as today) under parallel execution instead.
		if !tools.IsReadOnlyForPlanMode(toolName) && a.planManager != nil && a.planManager.IsExecuting() && a.inFlightDelegatedSteps.Load() == 1 {
			if p := a.planManager.GetCurrentPlan(); p != nil {
				stepID := a.planManager.GetCurrentStepID()
				if stepID > 0 {
					a.captureStepRollbackFromToolArgs(p, stepID, toolName, args)
					p.RecordStepEffect(stepID, toolName, args)
					_ = a.saveCurrentPlanWithVisibility("delegated tool start")
				}
			}
		}
		a.journalEvent("tool_start", map[string]any{
			"tool":     toolName,
			"args":     args,
			"agent_id": agentID,
		})
	case "tool_end":
		// Sub-agent tool calls never reach recordToolPhaseOutcome (that is the
		// foreground executor's observer), so counting only there would report
		// a delegation-only tool as never used.
		a.toolUsage.Record(toolName)
		a.touchStepHeartbeat()
		a.journalEvent("tool_end", map[string]any{
			"tool":     toolName,
			"agent_id": agentID,
			"success":  success,
		})
	case "start":
		a.touchStepHeartbeat()
		a.journalEvent("agent_start", map[string]any{
			"agent_id":   agentID,
			"agent_type": agentType,
			"task":       previewForJournal(prompt),
		})
	case "complete", "failed":
		a.journalEvent("agent_end", map[string]any{
			"agent_id": agentID,
			"status":   status,
		})
	}

	a.currentPresenter().SubAgentActivity(agentID, agentType, prompt, toolName, args, status, success, summary)
}

func (p *tuiPresenter) SubAgentActivity(agentID, agentType, prompt, toolName string, args map[string]any, status string, success bool, summary string) {
	if p.app.hasProgram() {
		p.app.safeSendToProgram(ui.SubAgentActivityMsg{
			AgentID:   agentID,
			AgentType: agentType,
			Task:      prompt,
			ToolName:  toolName,
			ToolArgs:  args,
			Status:    status,
			Success:   success,
			Summary:   summary,
		})
	}
}

// stopHookVerdict returns one follow-up request or an intentional terminal
// stop. The continuation is checked again, but cannot schedule a second pass.
func (a *App) stopHookVerdict(ctx context.Context, response string, continued bool) (string, error) {
	if a.hooksManager == nil {
		return "", nil
	}
	if a.executor != nil {
		ctx = a.executor.SkillInvocationContext(ctx)
	}
	if a.registry != nil {
		ctx = tools.ContextWithSkillHooks(ctx, a.registry, a.hooksManager)
	}

	// End-of-turn gate: on cancellation (user Esc / deadline) skip the hooks
	// entirely. Running them with a dead ctx makes every hook subprocess fail
	// immediately with "context canceled"; a FailOnError stop hook would then
	// spuriously enqueue a continuation turn for work the user just interrupted
	// (and journal a meaningless error). The stopHookActive flag is reset by
	// CancelProcessing on the cancel path, so returning here can't strand it.
	// Same "skip, preserve work on ctx.Err()" discipline as enforceDoneGate and
	// runCompletionReviewIfNeeded (v0.100.47).
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	info := hooks.RuntimeInfoFromContext(ctx)
	info.StopHookActive = continued
	ctx = hooks.ContextWithRuntimeInfo(ctx, info)
	results := a.hooksManager.RunStopInDir(ctx, a.workDir, response)
	for _, r := range results {
		if r.Error != nil {
			a.journalEvent("stop_hook", map[string]any{
				"hook":  r.Hook.Name,
				"error": r.Error.Error(),
			})
		}
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}

	if stopped, ok := tools.HookStopResult(results); ok {
		return "", tools.HookStoppedError(stopped)
	}
	blocked, ok := hooks.Blocked(results)
	if !ok {
		return "", nil
	}
	// RunStop may have been in-flight when Esc cancelled the turn. Recheck after
	// the subprocess returns: a context-insensitive/FailOnError hook can report a
	// block on cancellation, but that verdict no longer owns a continuation.
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	name := blocked.Hook.Name
	if name == "" {
		name = blocked.Hook.Command
	}
	reason := strings.TrimSpace(blocked.Output)
	if reason == "" && blocked.Error != nil {
		reason = blocked.Error.Error()
	}

	if continued {
		return "", &tools.HookExecutionStoppedError{Reason: fmt.Sprintf("Stop hook %q still blocks completion after one continuation: %s", name, reason)}
	}
	return fmt.Sprintf("[Stop hook %q asks you to continue] %s", name, reason), nil
}

// runStopHooks uses the interactive FIFO for one bounded follow-up. Headless
// execution handles the same verdict synchronously inside its invocation.
func (a *App) runStopHooks(ctx context.Context, response string) {
	if ctx.Err() != nil {
		return
	}
	a.mu.Lock()
	wasContinuation := a.stopHookActive
	a.stopHookActive = false
	headless := a.headlessDirect
	a.mu.Unlock()
	followUp, err := a.stopHookVerdict(ctx, response, wasContinuation)
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		a.currentPresenter().Warning(err.Error())
		a.recordHeadlessTerminalOutcome("hook_stopped", err.Error())
		a.safeSendToProgram(ui.ErrorMsg(err))
		return
	}
	if followUp == "" {
		return
	}
	if headless {
		a.recordHeadlessTerminalOutcome("hook_stopped", followUp)
		a.currentPresenter().Warning(followUp)
		return
	}
	// Serialize the post-hook decision with the same authoritative Esc barrier
	// as FIFO/recovery ownership. Either the continuation is committed first and
	// a later Esc resets+drains it, or cancellation wins and this code observes
	// the dead context/closed gate without reviving stopHookActive.
	a.sessionLeaseMu.Lock()
	a.mu.Lock()
	if ctx.Err() != nil || a.dropSteerLeftovers {
		a.mu.Unlock()
		a.sessionLeaseMu.Unlock()
		return
	}
	a.stopHookActive = true
	if _, ok := a.enqueuePending(followUp); !ok {
		// Queue full — drop the continuation rather than displace user input.
		a.stopHookActive = false
		a.mu.Unlock()
		a.sessionLeaseMu.Unlock()
		a.currentPresenter().Warning("Stop hook wanted a continuation but the queue is full: " + followUp)
		return
	}
	a.mu.Unlock()
	a.sessionLeaseMu.Unlock()
	a.currentPresenter().Warning(truncateRunesApp(followUp, 160))
}

// truncateRunesApp rune-safely truncates s to max runes for toast display.
func truncateRunesApp(s string, max int) string {
	s = strings.TrimSpace(s)
	if idx := strings.IndexByte(s, '\n'); idx >= 0 {
		s = strings.TrimSpace(s[:idx])
	}
	runes := []rune(s)
	if max <= 0 || len(runes) <= max {
		return s
	}
	return string(runes[:max]) + "…"
}
