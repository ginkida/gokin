package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"gokin/internal/claudesources"
	"gokin/internal/client"
	"gokin/internal/config"
	"gokin/internal/donegate"
	"gokin/internal/hooks"
	"gokin/internal/logging"
	"gokin/internal/memory"
	"gokin/internal/permission"
	"gokin/internal/tools"
)

// Constants for resource management
const (
	// MaxAgentResults is the maximum number of agent results to keep in memory
	MaxAgentResults = 100
	// MaxCompletedAgents is the maximum number of completed agents to keep
	MaxCompletedAgents = 50
)

// ActivityReporter is an interface for reporting agent activity.
type ActivityReporter interface {
	ReportActivity()
}

// Runner manages the execution of multiple agents.
type Runner struct {
	ctx          context.Context
	client       client.Client
	baseRegistry tools.ToolRegistry
	workDir      string
	agents       map[string]*Agent
	results      map[string]*AgentResult
	store        *AgentStore
	permissions  *permission.Manager
	hooks        *hooks.Manager

	// Activity reporting
	activityReporter ActivityReporter

	// Inter-agent communication
	messengerFactory func(agentID string) *AgentMessenger

	ctxCfg          *config.ContextConfig
	deferredSchemas bool // Default for workers without an owning conversation context; guarded by mu.
	// modelRoundTimeout is copied into every spawned agent and propagated to
	// existing agents when runtime configuration changes. Guarded by r.mu.
	modelRoundTimeout time.Duration

	// Error learning (Phase 3)
	errorStore *memory.ErrorStore

	// Phase 5: Agent system improvements
	typeRegistry      *AgentTypeRegistry
	strategyOptimizer *StrategyOptimizer
	metaAgent         *MetaAgent

	// Phase 6: Tree Planner
	treePlanner            *TreePlanner
	planningModeEnabled    bool // Global planning mode flag
	requireApprovalEnabled bool // Global require approval flag

	// Phase 7: Delegation Metrics
	delegationMetrics *DelegationMetrics

	// Callback for context compaction when plan is approved
	onPlanApproved func(planSummary string)

	// Callbacks for background task tracking (UI updates)
	onAgentStart    func(id, agentType, description string)
	onAgentComplete func(id string, result *AgentResult)
	// Lifecycle-agnostic accounting callback. Unlike onAgentComplete (background
	// UI), this fires for every completed Run: sync, async, coordinated, resumed.
	onAgentUsage func(id string, result *AgentResult)

	// Phase 2: Progress tracking callback
	onAgentProgress func(id string, progress *AgentProgress)

	// Scratchpad state
	onScratchpadUpdate func(content string)
	sharedScratchpad   string

	// Phase 2: Shared memory for inter-agent communication
	sharedMemory *SharedMemory

	// User input callback
	onInput func(prompt string) (string, error)

	// Phase 2: Example store for few-shot learning
	exampleStore ExampleStoreInterface

	// Phase 2: Prompt optimizer
	promptOptimizer *PromptOptimizer

	// File predictor for enhanced error recovery
	predictor PredictorInterface

	// Thinking callback for UI display
	onThinking func(text string)

	// Sub-agent activity callback for UI updates.
	//
	// The `prompt` argument is populated only on the "start" status — for
	// tool-level events (tool_start, tool_end) and completion (complete,
	// failed) it's empty because the UI already captured the task at start.
	// On a tool_end event, success + summary carry the tool's OUTCOME so the
	// UI can render a meaningful one-line result; zero-valued otherwise.
	onSubAgentActivity func(agentID, agentType, prompt, toolName string, args map[string]any, status string, success bool, summary string)

	// Per-agent completion notifications used by WaitWithContext. Every waiter
	// for the same agent shares one channel, which is closed only when that
	// agent's final result is published. Guarded by mu.
	resultWaiters map[string]*resultWaitState

	// activeRuns is the in-process execution lease ledger. A persisted state or
	// checkpoint may be discovered by several resume paths concurrently; only
	// one of them may execute a given agent ID at a time. Guarded by mu.
	activeRuns map[string]*agentRunLease

	// Weak model mode: extra guidance for weaker models
	weakModelMode bool

	// thinkingMode (config.ThinkingMode{Auto,On,Off}) — reasoning intent applied
	// per spawned agent by SubAgentThinkingBudget. Empty resolves to auto.
	thinkingMode string

	// grantedDirs are the user-approved directories outside workDir (the
	// effective allowed-dir list: persisted config dirs ++ session /add-dir
	// grants). Non-isolated agents share the foreground registry and inherit
	// grants automatically; ISOLATED agents get a fresh registry clone, so the
	// spawn path applies these to that clone. Guarded by r.mu.
	grantedDirs []string

	// Provider used by spawned agents to fetch the list of files already read
	// in the session. Wired in from app/builder to the tools.FileReadTracker.
	recentFilesProvider func(limit int) []string

	// Provider used by spawned agents to fetch files modified in this session.
	// Wired from app/builder to the tools.FileWriteTracker.
	modifiedFilesProvider func(limit int) []string

	// Workspace isolation for supported sub-agents
	workspaceIsolationEnabled bool
	workspaceBaseRef          claudesources.WorktreeBaseRef
	workspaceReviewHandler    func(context.Context, []WorkspaceChangePreview) ([]string, error)

	// Rate limiting callback (adaptive)
	onRateLimit func(rl *client.RateLimitMetadata)

	// Done-gate policy inherited by newly spawned agents.
	doneGatePolicy *donegate.Policy

	mu sync.RWMutex
}

// agentByExactID looks up an agent by its EXACT id — unlike GetActiveAgent,
// it never falls back to "the first agent" on an empty/unknown id. Used by
// AgentMessenger to find the specific parent agent whose live run context it
// should derive helper-agent contexts from.
func (r *Runner) agentByExactID(id string) *Agent {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.agents[id]
}

// GetActiveAgent returns an agent by ID, or the first active agent if ID is empty.
func (r *Runner) GetActiveAgent(id string) *Agent {
	r.mu.RLock()
	defer r.mu.RUnlock()

	if id != "" {
		return r.agents[id]
	}

	// Fallback: return the first agent (in plans, there is usually one active at a time)
	for _, a := range r.agents {
		return a
	}

	return nil
}

// InjectSteer queues a steering message (e.g. a MetaAgent stuck-intervention)
// into a running agent's history so the model acts on it next turn. No-op if the
// agent is gone. Returns true if an agent was found to receive it.
func (r *Runner) InjectSteer(agentID, msg string) bool {
	a := r.GetActiveAgent(agentID)
	if a == nil {
		return false
	}
	a.QueueSteer(msg)
	return true
}

// GetThought returns the accumulated reasoning/thought for an agent.
func (r *Runner) GetThought(id string) string {
	r.mu.RLock()
	defer r.mu.RUnlock()

	if a, ok := r.agents[id]; ok {
		a.onThinkingMu.Lock()
		defer a.onThinkingMu.Unlock()
		return a.Thought
	}

	return ""
}

type runnerAgentDeps struct {
	deferredSchemas     bool
	ctxCfg              *config.ContextConfig
	modelRoundTimeout   time.Duration
	errorStore          *memory.ErrorStore
	predictor           PredictorInterface
	sharedMemory        *SharedMemory
	sharedScratchpad    string
	scratchpadCallback  func(string)
	typeRegistry        *AgentTypeRegistry
	onInput             func(string) (string, error)
	client              client.Client
	baseRegistry        tools.ToolRegistry
	workDir             string
	permissions         *permission.Manager
	hooks               *hooks.Manager
	messengerFactory    func(agentID string) *AgentMessenger
	strategyOptimizer   *StrategyOptimizer
	delegationMetrics   *DelegationMetrics
	metaAgent           *MetaAgent
	treePlanner         *TreePlanner
	planningModeEnabled bool
	requireApproval     bool
	onPlanApproved      func(planSummary string)
	onThinking          func(text string)
	exampleStore        ExampleStoreInterface
	promptOptimizer     *PromptOptimizer
	workspaceIsolation  bool
	workspaceBaseRef    claudesources.WorktreeBaseRef
	doneGatePolicy      *donegate.Policy
}

// SetPermissions sets the permission manager for agents.
func (r *Runner) SetPermissions(mgr *permission.Manager) {
	r.mu.Lock()
	r.permissions = mgr
	r.mu.Unlock()
}

// ResolveSkillModelSettings uses the same client snapshot as agent creation;
// it does not change the runner, foreground client, or stored configuration.
func (r *Runner) ResolveSkillModelSettings(model, effort string) (string, string, error) {
	return client.ResolveSkillModelSettings(r.snapshotAgentDeps().client, model, effort)
}

// SetHooks installs the same trusted hook policy on foreground-created and
// recovered sub-agents. Existing agents are updated outside r.mu so their own
// state locks cannot invert the Runner lock order.
func (r *Runner) SetHooks(mgr *hooks.Manager) {
	r.mu.Lock()
	r.hooks = mgr
	agents := make([]*Agent, 0, len(r.agents))
	for _, agent := range r.agents {
		agents = append(agents, agent)
	}
	r.mu.Unlock()
	for _, agent := range agents {
		agent.SetHooks(mgr)
	}
}

// SetActivityReporter sets the activity reporter.
func (r *Runner) SetActivityReporter(reporter ActivityReporter) {
	r.mu.Lock()
	r.activityReporter = reporter
	r.mu.Unlock()
}

// SetContextConfig sets the context configuration for agents.
func (r *Runner) SetContextConfig(cfg *config.ContextConfig) {
	r.mu.Lock()
	r.ctxCfg = cfg
	r.mu.Unlock()
}

// SetDeferredSchemas supplies the mode for workers with no conversation owner.
// Active and restored agents keep their pinned publication profile.
func (r *Runner) SetDeferredSchemas(enabled bool) {
	r.mu.Lock()
	r.deferredSchemas = enabled
	r.mu.Unlock()
}

// SetModelRoundTimeout applies the configured per-round cap to future and
// already-created agents. Existing in-flight rounds retain their original
// context deadline; subsequent rounds use the new value.
func (r *Runner) SetModelRoundTimeout(timeout time.Duration) {
	if timeout <= 0 {
		timeout = client.DefaultModelRoundTimeout
	}
	r.mu.Lock()
	r.modelRoundTimeout = timeout
	agents := make([]*Agent, 0, len(r.agents))
	for _, agent := range r.agents {
		agents = append(agents, agent)
	}
	r.mu.Unlock()
	for _, agent := range agents {
		agent.SetModelRoundTimeout(timeout)
	}
}

// ModelRoundTimeout returns the effective cap inherited by newly spawned
// agents and propagated to existing ones.
func (r *Runner) ModelRoundTimeout() time.Duration {
	r.mu.RLock()
	timeout := r.modelRoundTimeout
	r.mu.RUnlock()
	if timeout <= 0 {
		return client.DefaultModelRoundTimeout
	}
	return timeout
}

// SetPlanningTimeout propagates an implicit plan-generation watchdog to the
// planner prototype and already-created agents. Explicit-vs-inherited policy
// is decided by App; Runner only publishes the selected effective value.
func (r *Runner) SetPlanningTimeout(timeout time.Duration) {
	r.mu.RLock()
	planner := r.treePlanner
	agents := make([]*Agent, 0, len(r.agents))
	for _, agent := range r.agents {
		agents = append(agents, agent)
	}
	r.mu.RUnlock()
	if planner != nil {
		planner.SetPlanningTimeout(timeout)
	}
	for _, agent := range agents {
		agent.SetPlanningTimeout(timeout)
	}
}

// SetErrorStore sets the error store for learning from errors.
func (r *Runner) SetErrorStore(store *memory.ErrorStore) {
	r.mu.Lock()
	r.errorStore = store
	r.mu.Unlock()
}

// GetErrorStore returns the error store.
func (r *Runner) GetErrorStore() *memory.ErrorStore {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.errorStore
}

// SetPredictor sets the file predictor for enhanced error recovery.
func (r *Runner) SetPredictor(p PredictorInterface) {
	r.mu.Lock()
	r.predictor = p
	r.mu.Unlock()
}

// SetTypeRegistry sets the agent type registry for dynamic types.
func (r *Runner) SetTypeRegistry(registry *AgentTypeRegistry) {
	r.mu.Lock()
	r.typeRegistry = registry
	r.mu.Unlock()
}

// GetTypeRegistry returns the agent type registry.
func (r *Runner) GetTypeRegistry() *AgentTypeRegistry {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.typeRegistry
}

// SetStrategyOptimizer sets the strategy optimizer for learning from outcomes.
func (r *Runner) SetStrategyOptimizer(optimizer *StrategyOptimizer) {
	r.mu.Lock()
	r.strategyOptimizer = optimizer
	r.mu.Unlock()
}

// GetStrategyOptimizer returns the strategy optimizer.
func (r *Runner) GetStrategyOptimizer() *StrategyOptimizer {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.strategyOptimizer
}

// SetMetaAgent sets the meta-agent for monitoring and optimization.
func (r *Runner) SetMetaAgent(meta *MetaAgent) {
	r.mu.Lock()
	r.metaAgent = meta
	r.mu.Unlock()
}

// GetMetaAgent returns the meta-agent.
func (r *Runner) GetMetaAgent() *MetaAgent {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.metaAgent
}

// SetTreePlanner sets the tree planner for planned execution.
func (r *Runner) SetTreePlanner(tp *TreePlanner) {
	r.mu.Lock()
	r.treePlanner = tp
	r.mu.Unlock()
}

// GetTreePlanner returns the tree planner.
func (r *Runner) GetTreePlanner() *TreePlanner {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.treePlanner
}

// IsPlanningModeEnabled returns the global planning mode enabled flag.
func (r *Runner) IsPlanningModeEnabled() bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.planningModeEnabled
}

// SetPlanningModeEnabled sets the global planning mode enabled flag.
func (r *Runner) SetPlanningModeEnabled(enabled bool) {
	r.mu.Lock()
	r.planningModeEnabled = enabled
	r.mu.Unlock()
}

// IsRequireApprovalEnabled returns the global require approval flag.
func (r *Runner) IsRequireApprovalEnabled() bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.requireApprovalEnabled
}

// SetRequireApprovalEnabled sets the global require approval flag.
func (r *Runner) SetRequireApprovalEnabled(enabled bool) {
	r.mu.Lock()
	r.requireApprovalEnabled = enabled
	r.mu.Unlock()
}

// SetDelegationMetrics sets the delegation metrics for adaptive delegation rules.
func (r *Runner) SetDelegationMetrics(dm *DelegationMetrics) {
	r.mu.Lock()
	r.delegationMetrics = dm
	r.mu.Unlock()
}

// GetDelegationMetrics returns the delegation metrics.
func (r *Runner) GetDelegationMetrics() *DelegationMetrics {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.delegationMetrics
}

// SetOnPlanApproved sets the callback for when a plan is approved.
// This callback is used to compact context and inject plan summary.
func (r *Runner) SetOnPlanApproved(callback func(planSummary string)) {
	r.mu.Lock()
	r.onPlanApproved = callback
	r.mu.Unlock()
}

// SetOnAgentStart sets the callback for when a background agent starts.
func (r *Runner) SetOnAgentStart(callback func(id, agentType, description string)) {
	r.mu.Lock()
	r.onAgentStart = callback
	r.mu.Unlock()
}

// SetOnAgentComplete sets the callback for when a background agent completes.
func (r *Runner) SetOnAgentComplete(callback func(id string, result *AgentResult)) {
	r.mu.Lock()
	r.onAgentComplete = callback
	r.mu.Unlock()
}

// SetOnAgentUsage sets the per-run accounting callback. The same agent ID may
// legitimately be reported again after Resume; each invocation is distinct.
func (r *Runner) SetOnAgentUsage(callback func(id string, result *AgentResult)) {
	r.mu.Lock()
	r.onAgentUsage = callback
	r.mu.Unlock()
}

func (r *Runner) reportAgentUsage(id string, result *AgentResult) {
	if result == nil {
		return
	}
	r.mu.RLock()
	callback := r.onAgentUsage
	runningAgent := r.agents[id]
	var invocationScope InvocationScope
	if runningAgent != nil {
		invocationScope = runningAgent.invocationScope
	}
	r.mu.RUnlock()
	if runningAgent != nil {
		func() {
			defer recoverAgentLifecycleCallback("usage checkpoint", id)
			client.CheckpointContextTokenUsage(runningAgent.RunContext())
		}()
	}
	if callback != nil {
		// Accounting/telemetry is ancillary. A buggy integration callback must
		// never turn a successfully completed agent into a panic failure or skip
		// the runner's remaining result/notification cleanup.
		func() {
			defer func() {
				if recovered := recover(); recovered != nil {
					logging.Error("agent usage callback panicked",
						"agent_id", id,
						"panic", recovered,
						"stack", logging.PanicStack())
				}
			}()
			snapshot := cloneAgentResult(result)
			// Normal Agent.Run results already carry the scope. Synthetic
			// terminal results (nil-result/panic recovery) may not, so recover
			// it from the still-registered agent before invoking accounting.
			if snapshot.InvocationScope.IsZero() {
				snapshot.InvocationScope = invocationScope
			}
			callback(id, snapshot)
		}()
	}
}

func recoverAgentLifecycleCallback(kind, id string) {
	if recovered := recover(); recovered != nil {
		logging.Error("agent lifecycle callback panicked",
			"callback", kind,
			"agent_id", id,
			"panic", recovered,
			"stack", logging.PanicStack())
	}
}

func invokeAgentStart(callback func(string, string, string), id, agentType, description string) {
	if callback == nil {
		return
	}
	defer recoverAgentLifecycleCallback("start", id)
	callback(id, agentType, description)
}

func invokeAgentComplete(callback func(string, *AgentResult), id string, result *AgentResult) {
	if callback == nil {
		return
	}
	defer recoverAgentLifecycleCallback("complete", id)
	callback(id, cloneAgentResult(result))
}

func invokeAgentProgress(callback func(string, *AgentProgress), id string, progress *AgentProgress) {
	if callback == nil {
		return
	}
	defer recoverAgentLifecycleCallback("progress", id)
	callback(id, progress)
}

func invokeSubAgentActivity(
	callback func(agentID, agentType, prompt, toolName string, args map[string]any, status string, success bool, summary string),
	agentID, agentType, prompt, toolName string,
	args map[string]any,
	status string,
	success bool,
	summary string,
) {
	if callback == nil {
		return
	}
	defer recoverAgentLifecycleCallback("sub_agent_activity", agentID)
	callback(agentID, agentType, prompt, toolName, args, status, success, summary)
}

// SetOnAgentProgress sets the callback for agent progress updates.
func (r *Runner) SetOnAgentProgress(callback func(id string, progress *AgentProgress)) {
	r.mu.Lock()
	r.onAgentProgress = callback
	r.mu.Unlock()
}

// SetWeakModelMode enables extra guidance for all agents created by this runner.
func (r *Runner) SetWeakModelMode(enabled bool) {
	r.mu.Lock()
	r.weakModelMode = enabled
	r.mu.Unlock()
}

// SetRecentFilesProvider wires a callback that spawned agents use to fetch
// already-read file paths for their post-compaction continuation hint.
func (r *Runner) SetRecentFilesProvider(fn func(limit int) []string) {
	r.mu.Lock()
	r.recentFilesProvider = fn
	r.mu.Unlock()
}

// SetModifiedFilesProvider wires a callback that returns file paths written or
// edited in this session. Injected into spawned agents' continuation hints.
func (r *Runner) SetModifiedFilesProvider(fn func(limit int) []string) {
	r.mu.Lock()
	r.modifiedFilesProvider = fn
	r.mu.Unlock()
}

// SetOnThinking sets the callback for thinking/reasoning content from agents.
func (r *Runner) SetOnThinking(fn func(string)) {
	r.mu.Lock()
	r.onThinking = fn
	r.mu.Unlock()
}

// SetOnScratchpadUpdate sets the callback for agent scratchpad updates.
// The callback is called asynchronously to avoid deadlock.
func (r *Runner) SetOnScratchpadUpdate(fn func(string)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.onScratchpadUpdate = func(content string) {
		// Update shared scratchpad atomically using a separate method
		// to avoid holding lock while calling user callback
		r.updateSharedScratchpad(content)
		// Call user callback outside any lock to prevent deadlock
		if fn != nil {
			fn(content)
		}
	}
}

// updateSharedScratchpad atomically updates the shared scratchpad.
func (r *Runner) updateSharedScratchpad(content string) {
	r.mu.Lock()
	r.sharedScratchpad = content
	r.mu.Unlock()
}

// SetSharedScratchpad sets the shared scratchpad content.
func (r *Runner) SetSharedScratchpad(content string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sharedScratchpad = content
}

// SetSharedMemory sets the shared memory for inter-agent communication.
func (r *Runner) SetSharedMemory(sm *SharedMemory) {
	r.mu.Lock()
	r.sharedMemory = sm
	r.mu.Unlock()
}

// GetSharedMemory returns the shared memory instance.
func (r *Runner) GetSharedMemory() *SharedMemory {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.sharedMemory
}

// ExampleStoreInterface defines the interface for example stores.
type ExampleStoreInterface interface {
	LearnFromSuccess(taskType, prompt, agentType, output string, duration time.Duration, tokens int) error
	GetSimilarExamples(prompt string, limit int) []TaskExampleSummary
	GetExamplesForContext(taskType, prompt string, limit int) string
}

// TaskExampleSummary contains a summary of a task example.
type TaskExampleSummary struct {
	ID          string
	TaskType    string
	InputPrompt string
	AgentType   string
	Duration    time.Duration
	Score       float64
}

// SetExampleStore sets the example store for few-shot learning.
func (r *Runner) SetExampleStore(store ExampleStoreInterface) {
	r.mu.Lock()
	r.exampleStore = store
	r.mu.Unlock()
}

// GetExampleStore returns the example store.
func (r *Runner) GetExampleStore() ExampleStoreInterface {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.exampleStore
}

// SetOnInput sets the callback for requesting user input.
func (r *Runner) SetOnInput(callback func(string) (string, error)) {
	r.mu.Lock()
	r.onInput = callback
	r.mu.Unlock()
}

// SetPromptOptimizer sets the prompt optimizer.
func (r *Runner) SetPromptOptimizer(optimizer *PromptOptimizer) {
	r.mu.Lock()
	r.promptOptimizer = optimizer
	r.mu.Unlock()
}

// SetWorkspaceIsolationEnabled toggles per-agent isolated workspaces for safe read-only agents.
func (r *Runner) SetWorkspaceIsolationEnabled(enabled bool) {
	r.mu.Lock()
	r.workspaceIsolationEnabled = enabled
	r.mu.Unlock()
}

func (r *Runner) SetWorkspaceBaseRef(base claudesources.WorktreeBaseRef) {
	r.mu.Lock()
	r.workspaceBaseRef = base
	r.mu.Unlock()
}

// SetDoneGateConfig applies the foreground done-gate config to future
// sub-agents. Existing agents keep their snapshot.
func (r *Runner) SetDoneGateConfig(cfg config.DoneGateConfig) {
	policy := donegate.Policy{
		Enabled:         cfg.Enabled,
		Mode:            "strict",
		FailClosed:      false, // sub-agents report failures; they do not hard-block the run
		CheckTimeout:    donegate.DefaultCheckTimeout,
		AutoFixAttempts: cfg.AutoFixAttempts,
	}
	switch strings.ToLower(strings.TrimSpace(cfg.Mode)) {
	case "normal", "strict":
		policy.Mode = strings.ToLower(strings.TrimSpace(cfg.Mode))
	case "":
		// Keep strict default.
	default:
		logging.Warn("invalid done-gate mode for agent runner; using strict", "mode", cfg.Mode)
	}
	if cfg.CheckTimeout > 0 {
		policy.CheckTimeout = cfg.CheckTimeout
	}

	r.mu.Lock()
	r.doneGatePolicy = &policy
	r.mu.Unlock()
}

// SetWorkspaceReviewHandler sets the callback used to review isolated workspace
// changes before apply-back into the primary workspace. The returned paths are
// the reviewed subset to apply; an empty subset rejects the apply-back.
func (r *Runner) SetWorkspaceReviewHandler(handler func(context.Context, []WorkspaceChangePreview) ([]string, error)) {
	r.mu.Lock()
	r.workspaceReviewHandler = handler
	r.mu.Unlock()
}

func validateReviewedWorkspaceFiles(previews []WorkspaceChangePreview, selected []string) ([]string, error) {
	selected, err := normalizeWorkspaceApplyPaths(selected)
	if err != nil {
		return nil, err
	}
	allowed := make(map[string]struct{}, len(previews))
	for _, preview := range previews {
		path := filepath.ToSlash(filepath.Clean(preview.FilePath))
		allowed[path] = struct{}{}
	}
	for _, path := range selected {
		if _, ok := allowed[path]; !ok {
			return nil, fmt.Errorf("file %q was not present in the review", path)
		}
	}
	return selected, nil
}

// SetOnSubAgentActivity sets the callback for sub-agent activity reporting.
// See the comment on the callback field for the contract of the `prompt` arg.
func (r *Runner) SetOnSubAgentActivity(fn func(agentID, agentType, prompt, toolName string, args map[string]any, status string, success bool, summary string)) {
	r.mu.Lock()
	r.onSubAgentActivity = fn
	r.mu.Unlock()
}

// GetPromptOptimizer returns the prompt optimizer.
func (r *Runner) GetPromptOptimizer() *PromptOptimizer {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.promptOptimizer
}

// reportActivity reports activity if configured.
func (r *Runner) reportActivity() {
	r.mu.RLock()
	reporter := r.activityReporter
	r.mu.RUnlock()

	if reporter != nil {
		reporter.ReportActivity()
	}
}

// NewRunner creates a new agent runner.
func NewRunner(ctx context.Context, c client.Client, registry tools.ToolRegistry, workDir string) *Runner {
	r := &Runner{
		ctx:               ctx,
		client:            c,
		baseRegistry:      registry,
		workDir:           workDir,
		agents:            make(map[string]*Agent),
		results:           make(map[string]*AgentResult),
		resultWaiters:     make(map[string]*resultWaitState),
		activeRuns:        make(map[string]*agentRunLease),
		modelRoundTimeout: client.DefaultModelRoundTimeout,
	}
	// Set up messenger factory
	r.messengerFactory = func(agentID string) *AgentMessenger {
		return NewAgentMessenger(ctx, r, agentID)
	}
	return r
}

func (r *Runner) snapshotAgentDeps() runnerAgentDeps {
	r.mu.RLock()
	defer r.mu.RUnlock()

	return runnerAgentDeps{
		deferredSchemas:     r.deferredSchemas,
		ctxCfg:              r.ctxCfg,
		modelRoundTimeout:   r.modelRoundTimeout,
		errorStore:          r.errorStore,
		predictor:           r.predictor,
		sharedMemory:        r.sharedMemory,
		sharedScratchpad:    r.sharedScratchpad,
		scratchpadCallback:  r.onScratchpadUpdate,
		typeRegistry:        r.typeRegistry,
		onInput:             r.onInput,
		client:              r.client,
		baseRegistry:        r.baseRegistry,
		workDir:             r.workDir,
		permissions:         r.permissions,
		hooks:               r.hooks,
		messengerFactory:    r.messengerFactory,
		strategyOptimizer:   r.strategyOptimizer,
		delegationMetrics:   r.delegationMetrics,
		metaAgent:           r.metaAgent,
		treePlanner:         r.treePlanner,
		planningModeEnabled: r.planningModeEnabled,
		requireApproval:     r.requireApprovalEnabled,
		onPlanApproved:      r.onPlanApproved,
		onThinking:          r.onThinking,
		exampleStore:        r.exampleStore,
		promptOptimizer:     r.promptOptimizer,
		workspaceIsolation:  r.workspaceIsolationEnabled,
		workspaceBaseRef:    r.workspaceBaseRef,
		doneGatePolicy:      r.doneGatePolicy,
	}
}

func cloneTreePlanner(tp *TreePlanner) *TreePlanner {
	if tp == nil {
		return nil
	}

	tp.mu.RLock()
	defer tp.mu.RUnlock()

	var cfgCopy *TreePlannerConfig
	if tp.config != nil {
		cfg := *tp.config
		cfgCopy = &cfg
	}

	clone := &TreePlanner{
		config:      cfgCopy,
		strategyOpt: tp.strategyOpt,
		reflector:   tp.reflector,
		client:      tp.client,
		trees:       make(map[string]*PlanTree),
	}
	clone.SetPlanningTimeout(tp.PlanningTimeout())
	return clone
}

func (r *Runner) newConfiguredAgent(
	ctx context.Context,
	deps runnerAgentDeps,
	agentType string,
	maxTurns int,
	model string,
	perms *permission.Manager,
) *Agent {
	return r.configureAgent(ctx, deps, agentType, maxTurns, model, perms, nil)
}

func (r *Runner) configureAgent(
	ctx context.Context,
	deps runnerAgentDeps,
	agentType string,
	maxTurns int,
	model string,
	perms *permission.Manager,
	savedWorktree *agentWorktreeState,
) *Agent {
	agentBaseRegistry := deps.baseRegistry
	agentWorkDir := strings.TrimSpace(deps.workDir)
	agentClient := deps.client
	_, turnScoped := tools.MaxTurnsFromContext(ctx)
	if _, budgeted := tools.InvocationBudgetLedgerFromContext(ctx); budgeted || turnScoped {
		agentClient = newInvocationBudgetClient(deps.client)
	}
	var isolated *isolatedWorkspace
	var isolationErr error
	parentToolCeiling, parentToolsRestricted := tools.AgentToolCapabilityCeilingFromContext(ctx)
	if parentToolsRestricted {
		agentBaseRegistry = tools.CloneRegistryForWorkDirWithToolCeiling(
			deps.baseRegistry, "", parentToolCeiling)
	}

	var definition *DynamicAgentType
	if deps.typeRegistry != nil {
		definition, _ = deps.typeRegistry.GetDynamic(agentType)
	}
	allowedTools := AgentType(agentType).AllowedTools()
	if definition != nil {
		allowedTools = definition.AllowedTools
		if definition.claudeDefinition || definition.plugin != nil {
			allowedTools, _ = claudeAgentToolNames(definition, agentBaseRegistry)
		}
	}
	isolationMode := resolveWorkspaceIsolationMode(allowedTools, deps)
	if savedWorktree != nil || tools.TaskWorktreeRequested(ctx) || (definition != nil && definition.Isolation == "worktree") {
		isolationMode = workspaceIsolationWorktree
	}
	if isolationMode != workspaceIsolationDisabled {
		var ws *isolatedWorkspace
		var err error
		if savedWorktree != nil {
			ws, err = restoreAgentWorktree(ctx, agentWorkDir, savedWorktree)
		}
		if ws == nil && err == nil && isolationMode == workspaceIsolationWorktree {
			ws, err = createHookWorktree(ctx, deps.hooks, agentWorkDir)
		}
		if ws == nil && err == nil {
			ws, err = prepareIsolatedWorkspace(ctx, agentWorkDir, isolationMode, deps.workspaceBaseRef)
		}
		if err != nil {
			isolationErr = fmt.Errorf("workspace isolation failed: %w", err)
			logging.Debug("failed to prepare isolated workspace", "agent_type", agentType, "workdir", agentWorkDir, "mode", isolationMode, "error", err)
		} else if ws != nil {
			isolated = ws
			if parentToolsRestricted {
				agentBaseRegistry = tools.CloneRegistryForWorkDirWithToolCeiling(
					deps.baseRegistry, ws.Root, parentToolCeiling)
			} else {
				agentBaseRegistry = tools.CloneRegistryForWorkDir(deps.baseRegistry, ws.Root)
			}
			// The clone starts workDir-scoped only; re-apply the user's granted
			// dirs so an isolated agent can still reach approved external dirs
			// (non-isolated agents inherit them via the shared foreground registry).
			r.mu.RLock()
			grants := append([]string(nil), r.grantedDirs...)
			r.mu.RUnlock()
			if len(grants) > 0 && isolationMode != workspaceIsolationWorktree {
				tools.SetAllowedDirsOnRegistry(agentBaseRegistry, grants)
			}
		}
	}

	var agent *Agent
	if definition != nil {
		agent = NewAgentWithDynamicType(
			definition, agentClient, agentBaseRegistry, agentWorkDir, maxTurns, model, perms, deps.ctxCfg,
		)
	}
	if agent == nil {
		kind := AgentType(agentType)
		if ParseAgentType(agentType) != kind {
			// A catalog entry may disappear between Task validation and
			// dispatch or while a persisted agent is waiting to resume.
			agent = NewAgent(kind, agentClient, tools.NewRegistry(), agentWorkDir, maxTurns, model, perms, deps.ctxCfg)
			agent.definitionError = fmt.Errorf("agent type %q is unavailable", agentType)
		} else {
			agent = NewAgent(kind, agentClient, agentBaseRegistry, agentWorkDir, maxTurns, model, perms, deps.ctxCfg)
		}
	}

	if isolationErr != nil {
		agent.definitionError = isolationErr
	}
	if isolationMode == workspaceIsolationWorktree {
		switch {
		case isolated != nil:
			agent.worktreeState = &agentWorktreeState{Path: isolated.Root, BaseCommit: isolated.BaseCommit, HookCreated: isolated.Strategy == "hook_worktree"}
		case savedWorktree != nil:
			binding := *savedWorktree
			agent.worktreeState = &binding
		default:
			agent.worktreeState = &agentWorktreeState{}
		}
	}
	agent.SetModelRoundTimeout(deps.modelRoundTimeout)
	agent.defaultDeferredSchemas = deps.deferredSchemas

	agent.ApplyThoroughness(tools.ThoroughnessFromContext(ctx), maxTurns)
	agent.SetHooks(deps.hooks)
	agent.SetOutputStyle(tools.OutputStyleFromContext(ctx))
	agent.LoadPinnedContext()

	// Apply settings from runner
	r.mu.RLock()
	weakMode := r.weakModelMode
	onRL := r.onRateLimit
	recentFiles := r.recentFilesProvider
	modifiedFiles := r.modifiedFilesProvider
	thinkingMode := r.thinkingMode
	r.mu.RUnlock()

	// Apply this agent's adaptive thinking budget by TYPE — its client is an
	// isolated clone (NewAgent), so this never races the foreground/siblings.
	// This is what makes thinking effective in /loop + delegated work, not just
	// the foreground router path.
	if agent.client != nil {
		agent.client.SetThinkingBudget(SubAgentThinkingBudget(agent.Type, thinkingMode))
	}

	if weakMode {
		agent.SetWeakModelMode(true)
	}
	if onRL != nil {
		agent.SetOnRateLimit(onRL)
	}
	if recentFiles != nil {
		agent.SetRecentFilesProvider(recentFiles)
	}
	if modifiedFiles != nil {
		agent.SetModifiedFilesProvider(modifiedFiles)
	}

	if deps.onInput != nil {
		agent.SetOnInput(deps.onInput)
	}
	if isolated != nil {
		agent.workDir = isolated.Root
		agent.isolatedWorkspace = isolated
		if isolationMode != workspaceIsolationWorktree {
			agent.SetAllowedRequestedTools(allowedRequestedToolsForIsolationMode(isolationMode))
		}
		if bt, ok := agent.registry.Get("bash"); ok {
			if bashTool, ok := bt.(*tools.BashTool); ok {
				if isolated.ApplyBackOnSuccess {
					bashTool.EnableManagedWorkspaceApplyBackMode(agent.workDir)
				} else {
					bashTool.SetWorkspaceBoundary(agent.workDir)
				}
			}
		}
	}

	if deps.messengerFactory != nil {
		messenger := deps.messengerFactory(agent.ID)
		agent.SetMessenger(messenger)
	}

	if deps.errorStore != nil && agent.reflector != nil {
		agent.reflector.SetErrorStore(deps.errorStore)
	}
	if deps.predictor != nil && agent.reflector != nil {
		agent.reflector.SetPredictor(deps.predictor)
	}
	if deps.sharedMemory != nil {
		agent.SetSharedMemory(deps.sharedMemory)
	}
	if deps.sharedScratchpad != "" {
		agent.stateMu.Lock()
		agent.Scratchpad = deps.sharedScratchpad
		agent.stateMu.Unlock()
	}
	if deps.scratchpadCallback != nil {
		agent.SetOnScratchpadUpdate(deps.scratchpadCallback)
	}

	if depth := DelegationDepthFromContext(ctx); depth > 0 && agent.delegation != nil {
		agent.delegation.SetDepth(depth)
	}
	if deps.delegationMetrics != nil && agent.delegation != nil {
		agent.delegation.SetDelegationMetrics(deps.delegationMetrics)
	}
	if deps.strategyOptimizer != nil && agent.delegation != nil {
		agent.delegation.SetStrategyOptimizer(deps.strategyOptimizer)
	}

	if deps.treePlanner != nil {
		planner := cloneTreePlanner(deps.treePlanner)
		// Planner expansion and replanning are billable model calls too. Bind
		// this per-agent clone to the same metered client and reflector instead
		// of retaining the runner prototype's unmetered dependencies.
		planner.client = agent.client
		planner.reflector = agent.reflector
		agent.SetTreePlanner(planner)
		if deps.planningModeEnabled {
			agent.EnablePlanningMode(nil)
		}
		agent.SetRequireApproval(deps.requireApproval)
		if deps.onPlanApproved != nil {
			agent.SetOnPlanApproved(deps.onPlanApproved)
		}
	}

	if deps.onThinking != nil {
		agent.SetOnThinking(deps.onThinking)
	}
	if deps.doneGatePolicy != nil {
		agent.SetDoneGatePolicy(*deps.doneGatePolicy)
	}
	// Capture before publication/async handoff. Every descendant of the
	// top-level invocation context carries the same opaque attribution token.
	agent.invocationScope = InvocationScopeFromContext(ctx)

	return agent
}

func (r *Runner) recordAgentExecutionLearning(
	deps runnerAgentDeps,
	agentType string,
	prompt string,
	result *AgentResult,
	duration time.Duration,
	strategyName string,
) {
	if result == nil || (result.Status != AgentStatusCompleted && result.Status != AgentStatusFailed) {
		// Progress and operator cancellation are not execution outcomes.
		return
	}

	success := result.Status == AgentStatusCompleted && result.Error == ""

	if deps.strategyOptimizer != nil {
		deps.strategyOptimizer.RecordExecution(agentType, strategyName, success, duration)
	}

	if success && deps.exampleStore != nil {
		output := result.Output
		go func() {
			defer func() {
				if r := recover(); r != nil {
					logging.Warn("panic in runner LearnFromSuccess goroutine", "panic", r)
				}
			}()
			if err := deps.exampleStore.LearnFromSuccess(
				agentType,
				prompt,
				agentType,
				output,
				duration,
				0,
			); err != nil {
				// Bumped Debug→Warn so chronic learning persistence
				// failures (disk full, sandboxed write blocked, perm
				// revoked) are visible in the default log level. Without
				// this, every learning event silently disappeared and
				// the agent's quality degraded over the session with no
				// signal anywhere.
				logging.Warn("failed to persist learning from successful agent run",
					"agent_type", agentType,
					"error", err)
			}
		}()
	}

	if deps.promptOptimizer != nil {
		deps.promptOptimizer.RecordExecution(agentType, prompt, success, 0, duration)
	}
}

func (r *Runner) newRestoredAgent(
	ctx context.Context,
	deps runnerAgentDeps,
	state *AgentState,
	perms *permission.Manager,
) *Agent {
	agent := r.configureAgent(ctx, deps, string(state.Type), state.MaxTurns, state.Model, perms, state.Worktree)
	agent.ID = state.ID
	return agent
}

func attachMetaAgentMonitoring(agent *Agent, meta *MetaAgent) {
	if meta == nil {
		return
	}

	meta.RegisterAgent(agent.ID, agent.Type)
	agentID := agent.ID
	agent.SetOnToolActivity(func(_ string, toolName string, _ map[string]any, status string, _ bool, _ string) {
		if status == "start" {
			meta.UpdateActivity(agentID, toolName, agent.GetTurnCount())
		}
	})
}

var workspaceIsolationReadOnlyTools = toolNameSet(
	"read", "glob", "grep", "tree", "list_dir", "diff", "todo", "env",
	"web_fetch", "web_search", "ask_user",
	"tools_list", "skill", "request_tool", "ask_agent",
	"enter_plan_mode", "update_plan_progress", "get_plan_status", "exit_plan_mode",
	"undo_plan", "redo_plan",
	"git_status", "git_diff", "git_log", "git_blame", "review_changes",
	"go_to_definition", "find_references",
	"run_tests", "verify_code", "check_impact",
	"task_output",
	"shared_memory", "update_scratchpad", "pin_context", "history_search",
	"memory", "memorize",
)

var workspaceIsolationApplyBackTools = toolNameSet(
	"read", "glob", "grep", "tree", "list_dir", "diff", "todo", "env",
	"web_fetch", "web_search", "ask_user",
	"tools_list", "skill", "request_tool", "ask_agent",
	"enter_plan_mode", "update_plan_progress", "get_plan_status", "exit_plan_mode",
	"undo_plan", "redo_plan",
	"git_status", "git_diff", "git_log", "git_blame", "review_changes",
	"go_to_definition", "find_references",
	"run_tests", "verify_code", "check_impact",
	"task_output",
	"shared_memory", "update_scratchpad", "pin_context", "history_search",
	"memory", "memorize",
	"write", "edit", "notebook_edit", "batch", "refactor", "copy", "move", "delete", "mkdir",
	"bash",
)

func toolNameSet(names ...string) map[string]struct{} {
	set := make(map[string]struct{}, len(names))
	for _, name := range names {
		set[name] = struct{}{}
	}
	return set
}

func allowedRequestedToolsForIsolationMode(mode workspaceIsolationMode) []string {
	switch mode {
	case workspaceIsolationReadOnly:
		return toolNameList(workspaceIsolationReadOnlyTools)
	case workspaceIsolationApplyBack:
		return toolNameList(workspaceIsolationApplyBackTools)
	default:
		return nil
	}
}

func toolNameList(set map[string]struct{}) []string {
	names := make([]string, 0, len(set))
	for name := range set {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func workspaceIsolationSupports(names []string, supported map[string]struct{}) bool {
	for _, name := range names {
		if _, ok := supported[name]; !ok {
			return false
		}
	}
	return true
}

func resolveWorkspaceIsolationMode(allowedTools []string, deps runnerAgentDeps) workspaceIsolationMode {
	if !deps.workspaceIsolation || strings.TrimSpace(deps.workDir) == "" || len(allowedTools) == 0 {
		return workspaceIsolationDisabled
	}
	if workspaceIsolationSupports(allowedTools, workspaceIsolationReadOnlyTools) {
		return workspaceIsolationReadOnly
	}
	if workspaceIsolationSupports(allowedTools, workspaceIsolationApplyBackTools) {
		return workspaceIsolationApplyBack
	}
	return workspaceIsolationDisabled
}

func (r *Runner) finalizeAgentWorkspace(agent *Agent, result *AgentResult) error {
	if agent == nil || result == nil {
		return nil
	}
	// Agent.Run normally publishes this itself. Keep the runner's synthesized
	// nil-result and panic paths equally fail-closed: they still know whether the
	// agent crossed a stateful execution boundary before losing its normal result.
	if attempts := agent.StatefulToolAttemptCount(); attempts > result.StatefulToolAttempts {
		result.StatefulToolAttempts = attempts
	}
	if agent.isolatedWorkspace == nil {
		return nil
	}

	if result.Metadata == nil {
		result.Metadata = make(map[string]any)
	}

	// Idempotency guard: this must run AT MOST ONCE per agent/result. The
	// normal (non-panicking) flow always reaches it exactly once, but the
	// panic-recovery defer in SpawnAsync/SpawnAsyncWithStreaming ALSO calls
	// it — and that defer wraps the ENTIRE goroutine, not just agent.Run().
	// If anything AFTER a successful normal-flow finalize (saveAgentState,
	// recordAgentExecutionLearning, or the onComplete callback) panics, the
	// same outer defer fires and would call this a SECOND time on an
	// already-cleaned-up workspace: isolatedWorkspace.Cleanup() re-runs
	// `git worktree remove` on a directory that no longer exists (fails,
	// setting a misleading isolated_workspace_cleanup_error alongside the
	// already-true isolated_workspace_cleaned), or worse, re-applies an
	// already-applied ApplyBack diff. Mark the guard FIRST, before any
	// side-effecting work, so a re-entrant call is a clean no-op.
	if result.Metadata["isolated_workspace_finalized"] == true {
		return nil
	}
	result.Metadata["isolated_workspace_finalized"] = true

	result.Metadata["isolated_workspace"] = true
	result.Metadata["isolated_workspace_strategy"] = agent.isolatedWorkspace.Strategy
	if agent.isolatedWorkspace.keepChanges {
		return finalizeExplicitAgentWorktree(agent.isolatedWorkspace, result)
	}
	if agent.isolatedWorkspace.ApplyBackOnSuccess {
		result.Metadata["isolated_workspace_apply_back_enabled"] = true
	}

	if result.IsSuccess() {
		if agent.isolatedWorkspace.ApplyBackOnSuccess {
			var reviewedFiles []string
			restrictToReviewedFiles := false
			r.mu.RLock()
			reviewHandler := r.workspaceReviewHandler
			r.mu.RUnlock()

			if reviewHandler != nil {
				previews, err := agent.isolatedWorkspace.ChangePreviews()
				if err != nil {
					reviewErr := fmt.Errorf("failed to review isolated workspace changes: %w", err)
					result.Status = AgentStatusFailed
					result.Error = reviewErr.Error()
					result.Metadata["isolated_workspace_review_error"] = reviewErr.Error()
					result.Metadata["isolated_workspace_dir"] = agent.workDir
					return reviewErr
				}
				if len(previews) > 0 {
					result.Metadata["isolated_workspace_review_required"] = true
					reviewCtx := agent.RunContext()
					if reviewCtx == nil {
						reviewCtx = context.Background()
					}
					approvedFiles, err := reviewHandler(reviewCtx, previews)
					if err != nil {
						reviewErr := fmt.Errorf("failed to review isolated workspace changes: %w", err)
						result.Status = AgentStatusFailed
						result.Error = reviewErr.Error()
						result.Metadata["isolated_workspace_review_error"] = reviewErr.Error()
						result.Metadata["isolated_workspace_dir"] = agent.workDir
						return reviewErr
					}
					reviewedFiles, err = validateReviewedWorkspaceFiles(previews, approvedFiles)
					if err != nil {
						reviewErr := fmt.Errorf("invalid isolated workspace review: %w", err)
						result.Status = AgentStatusFailed
						result.Error = reviewErr.Error()
						result.Metadata["isolated_workspace_review_error"] = reviewErr.Error()
						result.Metadata["isolated_workspace_dir"] = agent.workDir
						return reviewErr
					}
					if len(reviewedFiles) == 0 {
						reviewErr := fmt.Errorf("isolated workspace changes rejected by user")
						result.Status = AgentStatusFailed
						result.Error = reviewErr.Error()
						result.Metadata["isolated_workspace_review_rejected"] = true
						result.Metadata["isolated_workspace_dir"] = agent.workDir
						return reviewErr
					}
					restrictToReviewedFiles = true
					result.Metadata["isolated_workspace_reviewed"] = true
					result.Metadata["isolated_workspace_review_files"] = len(previews)
					result.Metadata["isolated_workspace_review_approved_files"] = len(reviewedFiles)
					result.Metadata["isolated_workspace_review_rejected_files"] = len(previews) - len(reviewedFiles)
				}
			}

			var applyResult *isolatedWorkspaceApplyBackResult
			var err error
			if restrictToReviewedFiles {
				applyResult, err = agent.isolatedWorkspace.ApplyBackFiles(reviewedFiles)
			} else {
				applyResult, err = agent.isolatedWorkspace.ApplyBack()
			}
			if err != nil {
				applyErr := fmt.Errorf("failed to apply isolated workspace changes: %w", err)
				result.Status = AgentStatusFailed
				result.Error = applyErr.Error()
				result.Metadata["isolated_workspace_apply_back_error"] = applyErr.Error()
				result.Metadata["isolated_workspace_dir"] = agent.workDir
				return applyErr
			}
			if applyResult != nil {
				result.Metadata["isolated_workspace_apply_back"] = len(applyResult.ChangedFiles) > 0
				result.Metadata["isolated_workspace_applied_files"] = applyResult.ChangedFiles
				result.Metadata["isolated_workspace_patch_bytes"] = applyResult.PatchBytes
				if applyResult.Mode != "" {
					result.Metadata["isolated_workspace_apply_back_mode"] = applyResult.Mode
				}
			}
		}

		if err := agent.isolatedWorkspace.Cleanup(); err != nil {
			result.Metadata["isolated_workspace_cleanup_error"] = err.Error()
			result.Metadata["isolated_workspace_dir"] = agent.workDir
			return nil
		}
		result.Metadata["isolated_workspace_cleaned"] = true
		return nil
	}

	// The run never succeeded (max-turn exhaustion, API failure, ctx timeout/
	// cancel) — its file changes were never applied back (ApplyBackOnSuccess
	// only fires above, gated on IsSuccess()), so nothing here is surfaced to
	// the user or the real repo. Clean up unconditionally so the worktree
	// (and its `git worktree` registration) don't leak — without this, EVERY
	// failed isolated run across a long-running /loop or repeated task-tool
	// spawns accumulated a `gokin-agent-worktree-*` temp dir forever, since
	// Runner.Cleanup(maxAge) only ever removes OutputFile and never touches
	// isolatedWorkspace. This is distinct from the deliberate "keep for
	// inspection" branches ABOVE (review-rejected / apply-back-conflict),
	// which stay untouched — those are informed, actionable failures within
	// an otherwise-successful run, not a run that never succeeded at all.
	result.Metadata["isolated_workspace_dir"] = agent.workDir
	if err := agent.isolatedWorkspace.Cleanup(); err != nil {
		result.Metadata["isolated_workspace_cleanup_error"] = err.Error()
	} else {
		result.Metadata["isolated_workspace_cleaned"] = true
	}
	return nil
}

func finalizeExplicitAgentWorktree(workspace *isolatedWorkspace, result *AgentResult) error {
	if workspace.Strategy == "hook_worktree" {
		result.Metadata["isolated_workspace_dir"] = workspace.Root
		result.Metadata["isolated_workspace_retained"] = true
		return nil
	}
	changed, err := workspace.HasWorktreeChanges(context.Background())
	if err == nil && !changed {
		err = workspace.Cleanup()
		if err == nil {
			result.Metadata["isolated_workspace_cleaned"] = true
			return nil
		}
	}
	err = errors.Join(err, workspace.releaseWorktreeLock())
	if err != nil {
		result.Metadata["isolated_workspace_cleanup_error"] = err.Error()
	}
	result.Metadata["isolated_workspace_dir"] = workspace.Root
	result.Metadata["isolated_workspace_retained"] = true
	return nil
}

// GetClient returns the underlying client.
func (r *Runner) GetClient() client.Client {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.client
}

// SetClient updates the underlying client.
func (r *Runner) SetClient(c client.Client) {
	r.mu.Lock()
	r.client = c
	r.mu.Unlock()
}

// SetThinkingMode sets the reasoning intent (auto/on/off) applied to each spawned
// sub-agent by TYPE (SubAgentThinkingBudget). Wired from the builder + ApplyConfig
// so a /thinking or /set change reaches background agents too — this is what
// closes the "sub-agents don't adapt thinking" gap. Guarded by r.mu like client.
func (r *Runner) SetThinkingMode(mode string) {
	r.mu.Lock()
	r.thinkingMode = config.ResolveThinkingMode(mode)
	r.mu.Unlock()
}

// SetGrantedDirs updates the user-approved directory list inherited by future
// ISOLATED sub-agent spawns (non-isolated agents share the foreground registry
// and are already covered). Called by App.applyGrantedDirsToTools on every
// /add-dir grant, revoke, and /clear. Idempotent.
func (r *Runner) SetGrantedDirs(dirs []string) {
	r.mu.Lock()
	r.grantedDirs = append([]string(nil), dirs...)
	r.mu.Unlock()
}

// cleanupOldResults removes old completed agents and results to prevent unbounded growth.
// Should be called periodically or when capacity is reached.
func (r *Runner) cleanupOldResults() {
	r.mu.Lock()
	defer r.mu.Unlock()

	// Clean up completed agents if we exceed the limit
	if len(r.agents) > MaxCompletedAgents {
		type agentEntry struct {
			id      string
			endTime time.Time
		}
		var completed []agentEntry
		for id, agent := range r.agents {
			if agent.GetStatus() == AgentStatusCompleted ||
				agent.GetStatus() == AgentStatusFailed ||
				agent.GetStatus() == AgentStatusCancelled {
				if r.resultHasConsumersLocked(id) {
					continue
				}
				completed = append(completed, agentEntry{id, agent.GetEndTime()})
			}
		}
		// Sort oldest first
		sort.Slice(completed, func(i, j int) bool {
			return completed[i].endTime.Before(completed[j].endTime)
		})
		// Remove oldest completed agents (keep MaxCompletedAgents/2)
		removeCount := len(r.agents) - MaxCompletedAgents/2
		if removeCount > len(completed) {
			removeCount = len(completed)
		}
		if removeCount > 0 {
			for i := range removeCount {
				delete(r.agents, completed[i].id)
			}
			logging.Debug("cleaned up old agents", "removed", removeCount)
		}
	}

	// Clean up old results if we exceed the limit
	if len(r.results) > MaxAgentResults {
		type resultEntry struct {
			id      string
			endTime time.Time
		}
		var completed []resultEntry
		for id, result := range r.results {
			if result.Completed {
				// A registered WaitWithContext owns this completion until it
				// consumes the snapshot installed by notifyResultReady. In
				// particular this prevents eviction both between publication and
				// notification and between notification and waiter scheduling.
				if r.resultHasConsumersLocked(id) {
					continue
				}
				endTime := time.Time{}
				if agent, ok := r.agents[id]; ok {
					endTime = agent.GetEndTime()
				}
				completed = append(completed, resultEntry{id, endTime})
			}
		}
		// Sort oldest first
		sort.Slice(completed, func(i, j int) bool {
			return completed[i].endTime.Before(completed[j].endTime)
		})
		removeCount := len(r.results) - MaxAgentResults/2
		if removeCount > len(completed) {
			removeCount = len(completed)
		}
		if removeCount > 0 {
			for i := range removeCount {
				// Remove the backing output file BEFORE dropping the map entry —
				// once the entry is gone the path is unrecoverable and the file
				// leaks forever. A long-running /loop spawns one agent per
				// iteration, so without this a multi-day loop accumulates
				// hundreds of orphaned .log files. Mirrors the Cleanup() path
				// (runner_result.go); os.Remove is best-effort/idempotent.
				if result, ok := r.results[completed[i].id]; ok && result.OutputFile != "" {
					os.Remove(result.OutputFile)
				}
				delete(r.results, completed[i].id)
				delete(r.agents, completed[i].id) // keep agents and results in sync
			}
			logging.Debug("cleaned up old results", "removed", removeCount)
		}
	}
}

// SetRateLimitCallback sets the rate limit callback for agents.
func (r *Runner) SetRateLimitCallback(cb func(rl *client.RateLimitMetadata)) {
	r.mu.Lock()
	r.onRateLimit = cb
	r.mu.Unlock()
}
