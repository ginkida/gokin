package tools

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"gokin/internal/config"
	"gokin/internal/hooks"

	"google.golang.org/genai"
)

type sdkTaskInvocationKey struct{}

type sdkTaskInvocation struct {
	runtimeID, parentID, prompt string
	batchMessages               bool
}

// SDKTaskInvocation returns the public launch call, submitted prompt and whether
// a user-invoked skill wants its messages delivered together after completion.
// The runtime ID keeps an inherited invocation from being used by other tools.
func SDKTaskInvocation(ctx context.Context) (toolUseID, prompt string, batchMessages bool) {
	runtimeID := hooks.RuntimeInfoFromContext(ctx).ToolUseID
	invocation, ok := ctx.Value(sdkTaskInvocationKey{}).(sdkTaskInvocation)
	if ok && invocation.runtimeID == runtimeID {
		return invocation.parentID, invocation.prompt, invocation.batchMessages
	}
	return runtimeID, "", false
}

// AgentProgress represents progress information from an agent.
type AgentProgress struct {
	AgentID       string
	CurrentStep   int
	TotalSteps    int
	CurrentAction string
	Elapsed       time.Duration
	ToolsUsed     []string
}

// AgentRunner interface for spawning and managing agents.
// This is implemented by agent.Runner to avoid import cycles.
type AgentRunner interface {
	Spawn(ctx context.Context, agentType string, prompt string, maxTurns int, model string) (string, error)
	SpawnAsync(ctx context.Context, agentType string, prompt string, maxTurns int, model string) string
	SpawnAsyncWithStreaming(ctx context.Context, agentType string, prompt string, maxTurns int, model string, onText func(string), onProgress func(id string, progress *AgentProgress)) string
	Resume(ctx context.Context, agentID string, prompt string) (string, error)
	ResumeAsync(ctx context.Context, agentID string, prompt string) (string, error)
	GetResult(agentID string) (AgentResult, bool)
}

// AgentResult represents the result from an agent execution.
type AgentResult struct {
	AgentID       string
	Type          string
	Model         string
	Provider      string
	EstimatedCost float64
	CostTracked   bool
	Status        string
	Output        string
	Error         string
	Duration      time.Duration
	Completed     bool
	OutputFile    string // Path to file-backed output stream (for incremental reads)
	WorktreePath  string
	PolicyBlock   *PolicyBlock
}

type taskWorktreeKey struct{}

// TaskWorktreeRequested reports an explicit isolation request on this Task call.
func TaskWorktreeRequested(ctx context.Context) bool {
	requested, _ := ctx.Value(taskWorktreeKey{}).(bool)
	return requested
}

// AgentTypeDefinition is the model-facing portion of an agent type. Tool
// allowlists and prompts intentionally stay inside the runner/agent packages;
// the task schema only needs a stable name and a concise selection hint.
type AgentTypeDefinition struct {
	Name        string
	Description string
	Model       string
	MaxTurns    int
}

// AgentTypeProvider supplies one coherent catalog snapshot. Implementations
// may be updated at runtime, so callers must not retain mutable internal data.
type AgentTypeProvider interface {
	SnapshotAgentTypes() []AgentTypeDefinition
}

// VersionedAgentTypeProvider lets TaskTool retain an immutable declaration
// until the provider publishes another catalog revision. Providers that cannot
// offer a coherent revision retain the previous always-refresh behavior.
type VersionedAgentTypeProvider interface {
	AgentTypeProvider
	AgentTypeRevision() uint64
}

// TaskTool spawns subagents to handle complex tasks.
type TaskTool struct {
	mu                       sync.RWMutex
	runner                   AgentRunner
	agentTypes               AgentTypeProvider
	agentTypeCeiling         []string
	toolCapabilityCeiling    []string
	toolCapabilityRestricted bool
	backgroundAllowed        bool
	schemaRevision           uint64
	declarationLocalRev      uint64
	declarationProviderRev   uint64
	declarationCache         *genai.FunctionDeclaration
}

// taskForegroundTimeout mirrors the agent package's per-type normal/quick/
// thorough wall-clock budgets. The task tool cannot import agent without an
// import cycle, but shared normal defaults come from config and its executor
// context must outlive the child-owned timeout;
// otherwise the generic two-minute tool deadline cancels a healthy foreground
// sub-agent long before it can finish and persist its partial result.
func taskForegroundTimeout(args map[string]any) time.Duration {
	if GetBoolDefault(args, "run_in_background", false) {
		return 0
	}
	if resume := strings.TrimSpace(GetStringDefault(args, "resume", "")); resume != "" {
		// A restored agent may be any type/thoroughness. Match the largest
		// built-in budget rather than guessing from absent args.
		return config.DefaultThoroughAgentTimeout
	}

	agentType := strings.TrimSpace(GetStringDefault(args, "subagent_type", ""))
	thoroughness := ParseThoroughness(GetStringDefault(args, "thoroughness", ""))
	if thoroughness == ThoroughnessThorough {
		return config.DefaultThoroughAgentTimeout
	}
	switch agentType {
	case "bash":
		switch thoroughness {
		case ThoroughnessQuick:
			return 3 * time.Minute
		default:
			return config.DefaultAgentTimeout
		}
	case "explore":
		switch thoroughness {
		case ThoroughnessQuick:
			return time.Minute
		default:
			return config.DefaultAgentTimeout
		}
	case "plan":
		switch thoroughness {
		case ThoroughnessQuick:
			return 2 * time.Minute
		default:
			return config.DefaultAgentTimeout
		}
	case "general":
		switch thoroughness {
		case ThoroughnessQuick:
			return 2 * time.Minute
		default:
			return config.DefaultAgentTimeout
		}
	default:
		// Guide and dynamic agent types inherit the shared normal budget.
		return config.DefaultAgentTimeout
	}
}

// taskNeedsModelRoundHeadroom reports whether the outer executor deadline must
// follow a runtime-raised model-round cap. Quick is the only deliberate
// stricter ceiling; normal, thorough, and resumed tasks need enough room for at
// least one complete provider response.
func taskNeedsModelRoundHeadroom(args map[string]any) bool {
	if GetBoolDefault(args, "run_in_background", false) {
		return false
	}
	if strings.TrimSpace(GetStringDefault(args, "resume", "")) != "" {
		return true
	}
	return ParseThoroughness(GetStringDefault(args, "thoroughness", "")) != ThoroughnessQuick
}

// NewTaskTool creates a new TaskTool instance.
func NewTaskTool() *TaskTool {
	return &TaskTool{backgroundAllowed: true, schemaRevision: 1}
}

// SetRunner sets the agent runner for spawning subagents.
func (t *TaskTool) SetRunner(runner AgentRunner) {
	t.mu.Lock()
	t.runner = runner
	t.mu.Unlock()
}

// SetAgentTypeProvider exposes built-in and loaded custom agent types to the
// model. The provider is shared by clones so runtime registrations appear on
// the next declaration/validation snapshot.
func (t *TaskTool) SetAgentTypeProvider(provider AgentTypeProvider) {
	t.mu.Lock()
	if t.agentTypes != nil || provider != nil {
		t.schemaRevision++
	}
	t.agentTypes = provider
	t.mu.Unlock()
}

// SetAgentTypeCeiling limits the types available to this task tool. Nil
// inherits the entire catalog; an empty slice allows no types.
func (t *TaskTool) SetAgentTypeCeiling(names []string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if (t.agentTypeCeiling == nil) != (names == nil) || !slices.Equal(t.agentTypeCeiling, names) {
		t.agentTypeCeiling = slices.Clone(names)
		t.schemaRevision++
	}
}

// SetToolCapabilityCeiling binds a cloned task tool to its parent agent's
// actual toolkit. A child receives the intersection of this ceiling and its
// own type allowlist; delegation can never recover authority filtered out of
// the parent. Passing nil is reserved for the unrestricted foreground tool.
func (t *TaskTool) SetToolCapabilityCeiling(names []string) {
	t.mu.Lock()
	t.toolCapabilityRestricted = names != nil
	t.toolCapabilityCeiling = normalizeToolNames(names)
	t.mu.Unlock()
}

// SetBackgroundAllowed controls whether the model may detach sub-agents from
// the current request. Headless callers disable this to keep terminal outcome
// and process lifetime deterministic.
func (t *TaskTool) SetBackgroundAllowed(allowed bool) {
	t.mu.Lock()
	if t.backgroundAllowed != allowed {
		t.schemaRevision++
	}
	t.backgroundAllowed = allowed
	t.mu.Unlock()
}

func (t *TaskTool) Name() string {
	return "task"
}

func (*TaskTool) runtimeDynamicDeclaration() {}

func (t *TaskTool) Description() string {
	return taskToolDescription(t.snapshot().agentTypeSnapshot())
}

func (t *TaskTool) Declaration() *genai.FunctionDeclaration {
	state := t.snapshot()
	providerRevision := uint64(0)
	cacheable := state.agentTypes == nil
	if provider, ok := state.agentTypes.(VersionedAgentTypeProvider); ok {
		providerRevision = provider.AgentTypeRevision()
		cacheable = true
	}
	if cacheable {
		t.mu.RLock()
		cached := t.declarationCache
		cachedLocal := t.declarationLocalRev
		cachedProvider := t.declarationProviderRev
		t.mu.RUnlock()
		if cached != nil && cachedLocal == state.schemaRevision && cachedProvider == providerRevision {
			return cached
		}
	}
	agentTypes := state.agentTypeSnapshot()
	typeNames := agentTypeNames(agentTypes)
	declaration := &genai.FunctionDeclaration{
		Name:        t.Name(),
		Description: taskToolDescription(agentTypes),
		Parameters: &genai.Schema{
			Type: genai.TypeObject,
			Properties: map[string]*genai.Schema{
				"prompt": {
					Type:        genai.TypeString,
					Description: "The task for the subagent to perform",
				},
				"subagent_type": {
					Type:        genai.TypeString,
					Description: "Registered agent type to spawn. See the task tool description for each type's specialization.",
					Enum:        typeNames,
				},
				"isolation": {
					Type:        genai.TypeString,
					Enum:        []string{"worktree"},
					Description: "Run the subagent in a separate Git worktree and retain it if it contains changes.",
				},
				"description": {
					Type:        genai.TypeString,
					Description: "A short description of the task (3-5 words)",
				},
				"run_in_background": {
					Type:        genai.TypeBoolean,
					Description: "If true, run the agent in the background and return immediately",
				},
				"max_turns": {
					Type:        genai.TypeInteger,
					Description: "Maximum number of agentic turns (API round-trips) before stopping. Default: 30.",
				},
				"model": {
					Type:        genai.TypeString,
					Description: "Model to use: 'flash' (fast), 'pro' (balanced). If not specified, inherits from parent.",
					Enum:        []string{"flash", "pro"},
				},
				"resume": {
					Type:        genai.TypeString,
					Description: "Agent ID to resume from previous execution. If provided, continues from saved state.",
				},
				"thoroughness": {
					Type:        genai.TypeString,
					Description: "Depth of agent investigation: 'quick' (fast, minimal analysis), 'normal' (default), 'thorough' (comprehensive, deep analysis). Applies to all agent types.",
					Enum:        []string{"quick", "normal", "thorough"},
				},
				"output_style": {
					Type:        genai.TypeString,
					Description: "Response format style: 'concise' (bullet points, minimal), 'normal' (default), 'detailed' (verbose with full explanations). Applies to all agent types.",
					Enum:        []string{"concise", "normal", "detailed"},
				},
			},
			Required: []string{"prompt"},
		},
	}
	if !state.backgroundAllowed {
		delete(declaration.Parameters.Properties, "run_in_background")
	}
	if len(typeNames) == 0 {
		delete(declaration.Parameters.Properties, "subagent_type")
		declaration.Parameters.Required = append(declaration.Parameters.Required, "resume")
	}
	if cacheable {
		// Do not retain a mixed provider snapshot if a concurrent registration
		// changed its revision while the declaration was being built.
		providerStillCurrent := true
		if provider, ok := state.agentTypes.(VersionedAgentTypeProvider); ok {
			providerStillCurrent = provider.AgentTypeRevision() == providerRevision
		}
		if providerStillCurrent {
			t.mu.Lock()
			if t.schemaRevision == state.schemaRevision {
				t.declarationCache = declaration
				t.declarationLocalRev = state.schemaRevision
				t.declarationProviderRev = providerRevision
			}
			t.mu.Unlock()
		}
	}
	return declaration
}

func (t *TaskTool) Validate(args map[string]any) error {
	state := t.snapshot()
	return validateTaskArgs(args, state.agentTypeSnapshot(), state.backgroundAllowed)
}

func validateTaskArgs(args map[string]any, agentTypes []AgentTypeDefinition, backgroundAllowed bool) error {
	prompt, ok := GetString(args, "prompt")
	if !ok || prompt == "" {
		return NewValidationError("prompt", "is required")
	}
	if runInBackground, _ := GetBool(args, "run_in_background"); runInBackground && !backgroundAllowed {
		return NewValidationError("run_in_background", "is not available in this execution mode")
	}

	// If resuming, we don't need subagent_type
	resume, _ := GetString(args, "resume")
	if value, specified := args["isolation"]; specified {
		if isolation, ok := value.(string); !ok || isolation != "worktree" {
			return NewValidationError("isolation", "must be worktree")
		}
		if resume != "" {
			return NewValidationError("isolation", "cannot be set when resuming an agent")
		}
	}
	if resume != "" {
		return nil
	}

	agentType, ok := GetString(args, "subagent_type")
	if !ok || agentType == "" {
		return NewValidationError("subagent_type", "is required when not resuming")
	}

	for _, definition := range agentTypes {
		if agentType == definition.Name {
			return nil
		}
	}

	return NewValidationError("subagent_type", fmt.Sprintf(
		"unknown agent type %q; available types: %s",
		agentType, strings.Join(agentTypeNames(agentTypes), ", ")))
}

func (t *TaskTool) Execute(ctx context.Context, args map[string]any) (ToolResult, error) {
	state := t.snapshot()
	agentTypes := state.agentTypeSnapshot()
	if err := validateTaskArgs(args, agentTypes, state.backgroundAllowed); err != nil {
		return NewErrorResult("validation error: " + err.Error()), nil
	}
	if state.runner == nil {
		return NewErrorResult("task runner not initialized"), nil
	}
	effectiveCeiling := state.toolCapabilityCeiling
	effectiveRestricted := state.toolCapabilityRestricted
	if parentCeiling, parentRestricted := ToolCapabilityCeilingFromContext(ctx); parentRestricted {
		if effectiveRestricted {
			effectiveCeiling = intersectToolCapabilities(effectiveCeiling, parentCeiling)
		} else {
			effectiveCeiling = parentCeiling
		}
		effectiveRestricted = true
	}
	if effectiveRestricted {
		ctx = ContextWithAgentToolCapabilityCeiling(ctx, effectiveCeiling)
	}
	ctx = context.WithValue(ctx, taskWorktreeKey{}, GetStringDefault(args, "isolation", "") == "worktree")

	prompt, _ := GetString(args, "prompt")
	runtimeID := hooks.RuntimeInfoFromContext(ctx).ToolUseID
	invocation := sdkTaskInvocation{runtimeID: runtimeID, parentID: runtimeID, prompt: prompt}
	if seed, ok := ctx.Value(forkedSkillKey{}).(forkedSkill); ok {
		invocation.batchMessages = seed.forUser
		if seed.toolUseID != "" {
			invocation.parentID = seed.toolUseID
		}
		if prompt == seed.rendered {
			invocation.prompt = seed.prompt
		}
	}
	ctx = context.WithValue(ctx, sdkTaskInvocationKey{}, invocation)
	agentType, _ := GetString(args, "subagent_type")
	description := GetStringDefault(args, "description", "")
	runInBackground := GetBoolDefault(args, "run_in_background", false)
	if state.backgroundAllowed {
		ctx = context.WithValue(ctx, backgroundTaskDescriptionKey{}, description)
	}
	maxTurns := GetIntDefault(args, "max_turns", 30)
	model := GetStringDefault(args, "model", "")
	definitionModel := ""
	for _, definition := range agentTypes {
		if definition.Name == agentType {
			definitionModel = definition.Model
			if _, explicit := args["max_turns"]; !explicit && definition.MaxTurns > 0 {
				maxTurns = definition.MaxTurns
			}
			break
		}
	}
	resume := GetStringDefault(args, "resume", "")
	if model == "" && resume == "" && (definitionModel == "" || definitionModel == "inherit") {
		if local, ok := ctx.Value(skillModelResolverKey{}).(skillModelResolver); ok && local.owner != nil && local.resolve != nil && SkillModelSettings(local.owner).Model != "" {
			var err error
			model, _, err = local.resolve("inherit", "")
			if err != nil {
				return NewErrorResult("delegated skill model: " + err.Error()), nil
			}
		}
	}
	thoroughnessStr := GetStringDefault(args, "thoroughness", "")
	outputStyleStr := GetStringDefault(args, "output_style", "")

	// Inject thoroughness into context
	if thoroughnessStr != "" {
		ctx = WithThoroughness(ctx, ParseThoroughness(thoroughnessStr))
	}

	// Inject output style into context
	if outputStyleStr != "" {
		ctx = WithOutputStyle(ctx, ParseOutputStyle(outputStyleStr))
	}

	// If resuming an existing agent
	if resume != "" {
		if state.agentTypeCeiling != nil {
			ctx = context.WithValue(ctx, taskResumeTypeCeilingKey{}, state.agentTypeCeiling)
		}
		if runInBackground {
			return t.executeResumeBackground(ctx, state.runner, resume, prompt, description)
		}
		return t.executeResumeForeground(ctx, state.runner, resume, prompt, description)
	}

	if runInBackground {
		return t.executeBackground(ctx, state.runner, agentType, prompt, description, maxTurns, model)
	}

	return t.executeForeground(ctx, state.runner, agentType, prompt, description, maxTurns, model)
}

type taskResumeTypeCeilingKey struct{}

type backgroundTaskDescriptionKey struct{}

func BackgroundTaskDescription(ctx context.Context) string {
	description, _ := ctx.Value(backgroundTaskDescriptionKey{}).(string)
	return description
}

func HasBackgroundTaskInvocation(ctx context.Context) bool {
	_, ok := ctx.Value(backgroundTaskDescriptionKey{}).(string)
	return ok
}

// ErrTaskBackgrounded means the host released the foreground waiter while the
// admitted agent kept running under its existing identity.
var ErrTaskBackgrounded = errors.New("agent task moved to the background")

// TaskAllowsResumeType checks the stored agent type against the calling task tool.
func TaskAllowsResumeType(ctx context.Context, name string) bool {
	ceiling, _ := ctx.Value(taskResumeTypeCeilingKey{}).([]string)
	return ceiling == nil || slices.Contains(ceiling, name)
}

type taskToolState struct {
	runner                   AgentRunner
	agentTypes               AgentTypeProvider
	agentTypeCeiling         []string
	toolCapabilityCeiling    []string
	toolCapabilityRestricted bool
	backgroundAllowed        bool
	schemaRevision           uint64
}

func (t *TaskTool) snapshot() taskToolState {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return taskToolState{
		runner:                   t.runner,
		agentTypes:               t.agentTypes,
		agentTypeCeiling:         t.agentTypeCeiling,
		toolCapabilityCeiling:    cloneTaskToolNames(t.toolCapabilityCeiling),
		toolCapabilityRestricted: t.toolCapabilityRestricted,
		backgroundAllowed:        t.backgroundAllowed,
		schemaRevision:           t.schemaRevision,
	}
}

func cloneTaskToolNames(names []string) []string {
	if names == nil {
		return nil
	}
	cloned := make([]string, len(names))
	copy(cloned, names)
	return cloned
}

func (t *TaskTool) clone() *TaskTool {
	state := t.snapshot()
	clone := NewTaskTool()
	clone.runner = state.runner
	clone.agentTypes = state.agentTypes
	clone.agentTypeCeiling = state.agentTypeCeiling
	clone.toolCapabilityCeiling = state.toolCapabilityCeiling
	clone.toolCapabilityRestricted = state.toolCapabilityRestricted
	clone.backgroundAllowed = state.backgroundAllowed
	return clone
}

func (state taskToolState) agentTypeSnapshot() []AgentTypeDefinition {
	byName := make(map[string]AgentTypeDefinition)
	for _, definition := range builtinAgentTypeDefinitions() {
		byName[definition.Name] = definition
	}
	if state.agentTypes != nil {
		for _, definition := range state.agentTypes.SnapshotAgentTypes() {
			definition.Name = strings.TrimSpace(definition.Name)
			definition.Description = strings.Join(strings.Fields(definition.Description), " ")
			if definition.Name == "" {
				continue
			}
			// A provider cannot redefine the model-facing meaning of a built-in.
			if _, builtin := byName[definition.Name]; builtin {
				continue
			}
			byName[definition.Name] = definition
		}
	}

	types := make([]AgentTypeDefinition, 0, len(byName))
	for _, definition := range byName {
		if state.agentTypeCeiling == nil || slices.Contains(state.agentTypeCeiling, definition.Name) {
			types = append(types, definition)
		}
	}
	sort.Slice(types, func(i, j int) bool { return types[i].Name < types[j].Name })
	return types
}

func builtinAgentTypeDefinitions() []AgentTypeDefinition {
	return []AgentTypeDefinition{
		{Name: "explore", Description: "Explore and analyze codebases with read-only search tools"},
		{Name: "bash", Description: "Execute focused shell commands"},
		{Name: "general", Description: "Handle general-purpose multi-step work"},
		{Name: "plan", Description: "Design implementation strategies with read-only planning tools"},
		{Name: "claude-code-guide", Description: "Answer CLI documentation and usage questions"},
	}
}

func agentTypeNames(agentTypes []AgentTypeDefinition) []string {
	names := make([]string, len(agentTypes))
	for i, definition := range agentTypes {
		names[i] = definition.Name
	}
	return names
}

func taskToolDescription(agentTypes []AgentTypeDefinition) string {
	if len(agentTypes) == 0 {
		return "No registered subagent types are available to spawn."
	}
	var description strings.Builder
	description.WriteString("Spawns a specialized subagent to handle complex tasks autonomously.\nAgent types:\n")
	for _, definition := range agentTypes {
		fmt.Fprintf(&description, "- %s: %s\n", definition.Name, definition.Description)
	}
	description.WriteString("\nUse for multi-step tasks, parallel exploration, or isolated command execution.")
	return description.String()
}

// maxSubAgentReportChars bounds how much of a sub-agent's transcript is folded
// back into the PARENT agent's context. An agent's conclusion is at the END of
// its transcript (like Claude Code's tail), so we keep the tail and point to the
// file-backed full output. Without this, a deep sub-agent (dozens of turns)
// dumps its entire narration into the parent window — the opposite of the
// "delegation is context-cheap" contract that makes sub-agents worth spawning.
const maxSubAgentReportChars = 6000

// writeSubAgentOutput appends a sub-agent's output to b, capped (rune-safe) to
// the final maxSubAgentReportChars with a truncation marker + OutputFile pointer
// when it overflows. The full transcript stays in OutputFile for task_output.
func writeSubAgentOutput(b *strings.Builder, out, outputFile string) {
	if out == "" {
		return
	}
	b.WriteString("### Output:\n")
	runes := []rune(out)
	if len(runes) <= maxSubAgentReportChars {
		b.WriteString(out)
		return
	}
	fmt.Fprintf(b, "[sub-agent transcript truncated to the final %d chars — the conclusion is below", maxSubAgentReportChars)
	if outputFile != "" {
		fmt.Fprintf(b, "; full output in %s (read it or use task_output for the rest)", outputFile)
	}
	b.WriteString("]\n…\n")
	b.WriteString(string(runes[len(runes)-maxSubAgentReportChars:]))
}

// errOrUnknown renders an error string, or a placeholder when nil.
func errOrUnknown(err error) string {
	if err != nil {
		return err.Error()
	}
	return "unknown error"
}

// failureReason picks the failure reason from the stored result.Error, falling
// back to the Spawn/Resume err — the agent sets result.Error only on its err!=nil
// path, so both carry the same reason on a real failure; either may be the one
// populated depending on where the failure originated.
func failureReason(resultErr string, spawnErr error) string {
	if resultErr != "" {
		return resultErr
	}
	if spawnErr != nil {
		return spawnErr.Error()
	}
	return ""
}

func (t *TaskTool) executeForeground(ctx context.Context, runner AgentRunner, agentType, prompt, description string, maxTurns int, model string) (ToolResult, error) {
	agentID, err := runner.Spawn(ctx, agentType, prompt, maxTurns, model)
	if errors.Is(err, ErrTaskBackgrounded) {
		return backgroundAgentResult(agentID, agentType, description, false), nil
	}
	// Spawn is synchronous and stores the agent's PARTIAL result (output + reason)
	// before returning a non-nil err — agent.Run sets result.Error only on the
	// err!=nil path, so the real failure shape is err!=nil. The old early-return
	// here ran BEFORE GetResult and discarded the sub-agent's built code / analysis
	// / half-finished edits, handing the parent a bare "Agent failed" with nothing
	// to continue from. Only a never-started spawn (empty agentID) is a true
	// failure with nothing to preserve.
	if agentID == "" {
		return NewErrorResult(fmt.Sprintf("Agent failed to start: %s", errOrUnknown(err))), nil
	}

	result, ok := runner.GetResult(agentID)
	if !ok {
		return NewErrorResult(fmt.Sprintf("Agent failed: %s", errOrUnknown(err))), nil
	}

	var output strings.Builder

	// Header
	if description != "" {
		fmt.Fprintf(&output, "## Task: %s\n\n", description)
	}
	fmt.Fprintf(&output, "Agent ID: %s\n", result.AgentID)
	fmt.Fprintf(&output, "Type: %s\n", result.Type)
	fmt.Fprintf(&output, "Status: %s\n", result.Status)
	fmt.Fprintf(&output, "Duration: %s\n\n", result.Duration.Round(time.Millisecond))

	// Result — surface the failure reason from result.Error OR the Spawn err.
	if reason := failureReason(result.Error, err); reason != "" {
		fmt.Fprintf(&output, "**Error:** %s\n\n", reason)
	}

	if result.WorktreePath != "" {
		fmt.Fprintf(&output, "Worktree: %s\n\n", result.WorktreePath)
	}
	writeSubAgentOutput(&output, result.Output, result.OutputFile)

	toolResult := NewSuccessResultWithData(output.String(), map[string]any{
		"agent_id": result.AgentID,
		"type":     result.Type,
		"status":   result.Status,
		"duration": result.Duration.String(),
	})
	addAgentWorktreeData(&toolResult, result.WorktreePath)
	return withAgentPolicyBlock(toolResult, result.PolicyBlock), nil
}

func (t *TaskTool) executeBackground(ctx context.Context, runner AgentRunner, agentType, prompt, description string, maxTurns int, model string) (ToolResult, error) {
	// Check for streaming callback in context
	onText := GetStreamingCallback(ctx)
	onProgress := GetProgressCallback(ctx)

	var agentID string
	if onText != nil || onProgress != nil {
		// Use streaming-enabled spawn
		var progressAdapter func(id string, progress *AgentProgress)
		if onProgress != nil {
			progressAdapter = func(id string, progress *AgentProgress) {
				if progress != nil {
					pct := float64(progress.CurrentStep) / float64(max(progress.TotalSteps, 1))
					onProgress(pct, progress.CurrentAction)
				}
			}
		}
		agentID = runner.SpawnAsyncWithStreaming(ctx, agentType, prompt, maxTurns, model, onText, progressAdapter)
	} else {
		// Use standard async spawn
		agentID = runner.SpawnAsync(ctx, agentType, prompt, maxTurns, model)
	}

	if agentID == "" {
		// SpawnAsync's only failure signal is an empty id (it logs and returns
		// when the run lease cannot be acquired). Without this the tool
		// reported success for an agent that was never created or started, and
		// the model then polled task_output with an empty id forever. Every
		// sibling spawn path already carries this guard.
		return NewErrorResult("agent failed to start in background: the runner could not acquire a run lease (see logs) — retry, or run the task in the foreground"), nil
	}
	return backgroundAgentResult(agentID, agentType, description, onText != nil), nil
}

func backgroundAgentResult(agentID, agentType, description string, streaming bool) ToolResult {
	var output strings.Builder
	output.WriteString("Agent spawned in background.\n\n")
	fmt.Fprintf(&output, "Agent ID: %s\n", agentID)
	fmt.Fprintf(&output, "Type: %s\n", agentType)
	if description != "" {
		fmt.Fprintf(&output, "Task: %s\n", description)
	}
	if streaming {
		output.WriteString("Streaming: enabled\n")
	}
	output.WriteString("\nUse task_output with this agent_id to check status and results.")

	return NewSuccessResultWithData(output.String(), map[string]any{
		"agent_id":   agentID,
		"type":       agentType,
		"background": true,
		"streaming":  streaming,
	})
}

func (t *TaskTool) executeResumeForeground(ctx context.Context, runner AgentRunner, agentID, prompt, description string) (ToolResult, error) {
	resumedID, err := runner.Resume(ctx, agentID, prompt)
	if errors.Is(err, ErrTaskBackgrounded) {
		agentType := ""
		if result, ok := runner.GetResult(resumedID); ok {
			agentType = result.Type
		}
		return backgroundAgentResult(resumedID, agentType, description, false), nil
	}
	// Resume stores the partial result before returning a non-nil err (same shape
	// as Spawn); only a true load/restore failure returns an empty resumedID. When
	// the agent actually resumed, surface its partial work instead of dropping it.
	if resumedID == "" {
		return NewErrorResult(fmt.Sprintf("Failed to resume agent: %s", errOrUnknown(err))), nil
	}

	result, ok := runner.GetResult(resumedID)
	if !ok {
		return NewErrorResult(fmt.Sprintf("Failed to resume agent: %s", errOrUnknown(err))), nil
	}

	var output strings.Builder

	// Header
	output.WriteString("## Agent Resumed\n\n")
	if description != "" {
		fmt.Fprintf(&output, "Task: %s\n", description)
	}
	fmt.Fprintf(&output, "Agent ID: %s\n", result.AgentID)
	fmt.Fprintf(&output, "Type: %s\n", result.Type)
	fmt.Fprintf(&output, "Status: %s\n", result.Status)
	fmt.Fprintf(&output, "Duration: %s\n\n", result.Duration.Round(time.Millisecond))

	// Result — surface the failure reason from result.Error OR the Resume err.
	if reason := failureReason(result.Error, err); reason != "" {
		fmt.Fprintf(&output, "**Error:** %s\n\n", reason)
	}

	if result.WorktreePath != "" {
		fmt.Fprintf(&output, "Worktree: %s\n\n", result.WorktreePath)
	}
	writeSubAgentOutput(&output, result.Output, result.OutputFile)

	toolResult := NewSuccessResultWithData(output.String(), map[string]any{
		"agent_id": result.AgentID,
		"type":     result.Type,
		"status":   result.Status,
		"duration": result.Duration.String(),
		"resumed":  true,
	})
	addAgentWorktreeData(&toolResult, result.WorktreePath)
	return withAgentPolicyBlock(toolResult, result.PolicyBlock), nil
}

func addAgentWorktreeData(result *ToolResult, path string) {
	if path != "" {
		result.Data.(map[string]any)["worktree_path"] = path
	}
}

func withAgentPolicyBlock(result ToolResult, block *PolicyBlock) ToolResult {
	if block == nil {
		return result
	}
	copy := *block
	result.PolicyBlock = &copy
	return result
}

func (t *TaskTool) executeResumeBackground(ctx context.Context, runner AgentRunner, agentID, prompt, description string) (ToolResult, error) {
	resumedID, err := runner.ResumeAsync(ctx, agentID, prompt)
	if err != nil {
		return NewErrorResult(fmt.Sprintf("Failed to resume agent: %s", err)), nil
	}

	var output strings.Builder
	output.WriteString("Agent resumed in background.\n\n")
	fmt.Fprintf(&output, "Agent ID: %s\n", resumedID)
	if description != "" {
		fmt.Fprintf(&output, "Task: %s\n", description)
	}
	output.WriteString("\nUse task_output with this agent_id to check status and results.")

	return NewSuccessResultWithData(output.String(), map[string]any{
		"agent_id":   resumedID,
		"background": true,
		"resumed":    true,
	}), nil
}
