package config

import (
	"maps"
	"slices"
	"strings"
	"time"

	"gokin/internal/mcpauth"
)

// Config represents the main application configuration.
type Config struct {
	API           APIConfig           `yaml:"api"`
	Model         ModelConfig         `yaml:"model"`
	Engine        EngineConfig        `yaml:"engine"`
	Tools         ToolsConfig         `yaml:"tools"`
	UI            UIConfig            `yaml:"ui"`
	Context       ContextConfig       `yaml:"context"`
	Permission    PermissionConfig    `yaml:"permission"`
	Plan          PlanConfig          `yaml:"plan"`
	DoneGate      DoneGateConfig      `yaml:"done_gate"`
	Hooks         HooksConfig         `yaml:"hooks"`
	Web           WebConfig           `yaml:"web"`
	Session       SessionConfig       `yaml:"session"`
	Memory        MemoryConfig        `yaml:"memory"`
	Logging       LoggingConfig       `yaml:"logging"`
	Audit         AuditConfig         `yaml:"audit"`
	RateLimit     RateLimitConfig     `yaml:"rate_limit"`
	Cache         CacheConfig         `yaml:"cache"`
	Watcher       WatcherConfig       `yaml:"watcher"`
	DiffPreview   DiffPreviewConfig   `yaml:"diff_preview"`
	MCP           MCPConfig           `yaml:"mcp"`
	Update        UpdateConfig        `yaml:"update"`
	SessionMemory SessionMemoryConfig `yaml:"session_memory"`
	Completion    CompletionConfig    `yaml:"completion"`

	// Runtime version information
	Version string `yaml:"-"`
	// Bare is an invocation-scoped startup mode. It is deliberately excluded
	// from YAML so `--bare` can never leak into or rewrite persistent config.
	Bare bool `yaml:"-"`
	// Debug fields are invocation-scoped. They keep App.Run and headless setup
	// from replacing a CLI-selected diagnostic sink with normal config logging.
	Debug       bool   `yaml:"-"`
	DebugFile   string `yaml:"-"`
	DebugFilter string `yaml:"-"`
	DebugLevel  string `yaml:"-"`

	// savePath pins an explicitly loaded --config file as the destination for
	// later runtime saves. Clone preserves it through the ordinary struct copy.
	savePath string
	// modelRoundTimeoutProjectPath records the project overlay that explicitly
	// owns tools.model_round_timeout. Runtime /timeout updates must write that
	// field back to the winning layer; saving only the global config would look
	// successful but be overridden again on the next launch.
	modelRoundTimeoutProjectPath string
	// modelRoundTimeoutGlobalValue is the pre-project value. Full saves target
	// the global/explicit config and must not serialize a repository overlay
	// into that user-wide layer.
	modelRoundTimeoutGlobalValue   time.Duration
	modelRoundTimeoutGlobalTracked bool

	// snapshotRevision is app-owned optimistic-concurrency metadata. It is
	// deliberately unexported and never serialized; commands only carry it back
	// through Clone/GetConfig -> ApplyConfig.
	snapshotRevision uint64
	snapshotTracked  bool
	snapshotMCP      MCPConfig
	snapshotMCPSet   bool

	removedProviderWarned bool
	runPreferences        *runtimePreferences
	projectOverlay        *projectOverlay
	saved                 *savedSettings
}

// EngineConfig selects the orchestration data plane. "auto" is deliberately
// the default: an eligible request triggers a real secure-runtime probe before
// the stateful REPL is advertised; all other requests stay process-free. The
// whole section is boot-wired because it determines registry shape, worker
// ownership, and enforced resource limits; changing it in a running process
// takes effect on the next launch.
type EngineConfig struct {
	Mode string     `yaml:"mode"` // auto, tools, or hybrid
	REPL REPLConfig `yaml:"repl"`
}

// REPLConfig bounds one session-scoped Python kernel. The interpreter and
// sandbox backend are runtime-detected rather than repository-configurable so
// a project config cannot point Gokin at an attacker-controlled executable.
type REPLConfig struct {
	CellTimeout      time.Duration `yaml:"cell_timeout"`
	MaxCodeBytes     int           `yaml:"max_code_bytes"`
	MaxResponseBytes int           `yaml:"max_response_bytes"`
	MaxMemoryBytes   int64         `yaml:"max_memory_bytes"`
}

// SetSnapshotRevision marks which authoritative app revision this candidate
// was cloned from.
func (c *Config) SetSnapshotRevision(revision uint64) {
	if c == nil {
		return
	}
	c.snapshotRevision = revision
	c.snapshotTracked = true
	c.snapshotMCP = cloneMCPConfig(c.MCP)
	c.snapshotMCPSet = true
}

// SnapshotRevision returns the candidate's optimistic-concurrency base.
func (c *Config) SnapshotRevision() (uint64, bool) {
	if c == nil {
		return 0, false
	}
	return c.snapshotRevision, c.snapshotTracked
}

// SnapshotMCP returns the MCP section present when this candidate was created.
// Section-scoped commits use it to merge their actual add/remove delta into a
// newer authoritative config instead of replacing a concurrently edited list.
func (c *Config) SnapshotMCP() (MCPConfig, bool) {
	if c == nil || !c.snapshotMCPSet {
		return MCPConfig{}, false
	}
	return cloneMCPConfig(c.snapshotMCP), true
}

// ClearSnapshotRevision turns a candidate into an internally owned committed
// config; the next GetConfig call assigns a fresh base.
func (c *Config) ClearSnapshotRevision() {
	if c == nil {
		return
	}
	c.snapshotRevision = 0
	c.snapshotTracked = false
	c.snapshotMCP = MCPConfig{}
	c.snapshotMCPSet = false
}

// Clone returns an independently owned configuration snapshot. Config values
// cross asynchronous command/app boundaries, so a shallow struct copy is not
// enough: maps and slices would still let a staged command mutate the live
// config before ApplyConfig commits it.
func (c *Config) Clone() *Config {
	if c == nil {
		return nil
	}
	clone := *c
	clone.API.environmentCredentials = maps.Clone(c.API.environmentCredentials)
	clone.API.Retry.Providers = maps.Clone(c.API.Retry.Providers)
	clone.Model.FallbackProviders = slices.Clone(c.Model.FallbackProviders)
	clone.Context.ModelWindows = maps.Clone(c.Context.ModelWindows)
	clone.Tools.AllowedDirs = slices.Clone(c.Tools.AllowedDirs)
	clone.Tools.AllowSecretPaths = slices.Clone(c.Tools.AllowSecretPaths)
	clone.Tools.Formatters = maps.Clone(c.Tools.Formatters)
	clone.Tools.Bash.BlockedCommands = slices.Clone(c.Tools.Bash.BlockedCommands)
	clone.Permission.Rules = maps.Clone(c.Permission.Rules)
	clone.Plan.VerifyPolicy.AllowContains = slices.Clone(c.Plan.VerifyPolicy.AllowContains)
	clone.Plan.VerifyPolicy.DenyContains = slices.Clone(c.Plan.VerifyPolicy.DenyContains)
	clone.Plan.VerifyPolicy.Profiles = maps.Clone(c.Plan.VerifyPolicy.Profiles)
	for key, profile := range clone.Plan.VerifyPolicy.Profiles {
		profile.AllowContains = slices.Clone(profile.AllowContains)
		profile.DenyContains = slices.Clone(profile.DenyContains)
		clone.Plan.VerifyPolicy.Profiles[key] = profile
	}
	clone.Hooks.Hooks = slices.Clone(c.Hooks.Hooks)
	clone.Hooks.TrustedWorkspaces = slices.Clone(c.Hooks.TrustedWorkspaces)
	clone.MCP = cloneMCPConfig(c.MCP)
	clone.snapshotMCP = cloneMCPConfig(c.snapshotMCP)
	return &clone
}

func cloneMCPConfig(source MCPConfig) MCPConfig {
	clone := source
	clone.Servers = slices.Clone(source.Servers)
	for i := range clone.Servers {
		clone.Servers[i].Args = slices.Clone(clone.Servers[i].Args)
		clone.Servers[i].Env = maps.Clone(clone.Servers[i].Env)
		clone.Servers[i].Headers = maps.Clone(clone.Servers[i].Headers)
		if clone.Servers[i].OAuth != nil {
			value := clone.Servers[i].OAuth.Clone()
			clone.Servers[i].OAuth = &value
		}
	}
	return clone
}

// CompletionConfig controls how the final response to the user is
// shaped after tool execution and gate checks complete.
type CompletionConfig struct {
	// EvidenceFooter appends a deterministic `Changed: X · Verified: Y`
	// block to the response when the turn touched files. Default: true.
	// Turn off only when the extra line is noisy (e.g. embedded in a
	// piped CLI workflow that parses raw model output).
	EvidenceFooter bool `yaml:"evidence_footer"`
}

// APIConfig holds API-related settings.
type APIConfig struct {
	// Environment credentials are runtime overlays. Retain the underlying
	// saved value so unrelated settings saves never copy the overlay to disk.
	environmentCredentials map[string]environmentCredential
	// keyEdits counts explicit /login and /logout changes by provider. A save
	// must carry them out even when the value here did not change.
	keyEdits map[string]int
	// Legacy field - for backwards compatibility
	APIKey            string `yaml:"api_key,omitempty"`
	LegacyKeyProvider string `yaml:"legacy_key_provider,omitempty"` // origin of api_key after switching providers

	// Separate keys for each provider
	GLMKey      string `yaml:"glm_key,omitempty"`
	DeepSeekKey string `yaml:"deepseek_key,omitempty"`
	KimiKey     string `yaml:"kimi_key,omitempty"`
	OllamaKey   string `yaml:"ollama_key,omitempty"` // Optional, for remote Ollama servers with auth

	RemovedProviderKeys `yaml:",inline"`

	// Ollama server URL (default: http://localhost:11434)
	OllamaBaseURL string `yaml:"ollama_base_url,omitempty"`

	// Active provider: glm, deepseek, kimi, ollama (default: glm)
	ActiveProvider string `yaml:"active_provider"`

	// Backend: legacy alias for ActiveProvider
	Backend string `yaml:"backend,omitempty"`

	// Retry configuration for API calls
	Retry RetryConfig `yaml:"retry"`
}

// HasOAuthToken is retained as a stub: OAuth flows were removed in v0.65.0,
// so no provider currently has OAuth credentials. Kept so call sites in the
// provider registry still compile.
func (c *APIConfig) HasOAuthToken(provider string) bool {
	return false
}

// GetActiveKey returns the API key for the active provider.
func (c *APIConfig) GetActiveKey() string {
	provider := c.GetActiveProvider()
	if p := GetProvider(provider); p != nil {
		if key := p.GetKey(c); key != "" {
			return key
		}
		return c.LegacyKeyFor(provider)
	}
	return ""
}

// GetActiveProvider returns the active provider name.
func (c *APIConfig) GetActiveProvider() string {
	if c.ActiveProvider != "" {
		return c.ActiveProvider
	}
	if c.Backend != "" {
		return c.Backend
	}
	return "glm"
}

// HasProvider checks if a provider has an API key configured.
// Note: Ollama doesn't require an API key for local servers.
func (c *APIConfig) HasProvider(provider string) bool {
	p := GetProvider(provider)
	if p == nil {
		return false
	}
	if p.KeyOptional && !p.HasOAuth {
		return true // e.g. ollama — no key needed
	}
	if p.KeyOptional && p.HasOAuth {
		return c.HasOAuthToken(provider)
	}
	if p.GetKey(c) != "" {
		return true
	}
	if p.HasOAuth && c.HasOAuthToken(provider) {
		return true
	}
	return c.LegacyKeyFor(provider) != ""
}

// SetProviderKey sets the API key for a specific provider.
func (c *APIConfig) SetProviderKey(provider, key string) {
	if p := GetProvider(provider); p != nil {
		p.SetKey(c, key)
		c.environmentCredentials = maps.Clone(c.environmentCredentials)
		delete(c.environmentCredentials, provider)
		c.markKeyEdit(provider)
	}
}

// RetryConfig holds retry settings for API calls.
type RetryConfig struct {
	MaxRetries        int                            `yaml:"max_retries"`         // Maximum number of retry attempts (default: 3)
	RetryDelay        time.Duration                  `yaml:"retry_delay"`         // Initial delay between retries (default: 1s)
	HTTPTimeout       time.Duration                  `yaml:"http_timeout"`        // First-response-header timeout (0 = provider default)
	StreamIdleTimeout time.Duration                  `yaml:"stream_idle_timeout"` // Max pause between SSE chunks (0 = provider default)
	Providers         map[string]ProviderRetryConfig `yaml:"providers,omitempty"` // Per-provider timeout overrides (e.g. glm/deepseek).
}

// ProviderRetryConfig holds retry timeout overrides for a specific provider.
type ProviderRetryConfig struct {
	HTTPTimeout       time.Duration `yaml:"http_timeout,omitempty"`        // Provider-specific HTTP timeout
	StreamIdleTimeout time.Duration `yaml:"stream_idle_timeout,omitempty"` // Provider-specific stream idle timeout
}

// ModelConfig holds model-related settings.
type ModelConfig struct {
	// New fields for simplified configuration
	Preset   string `yaml:"preset"`   // Model preset: coding, fast, balanced, creative
	Provider string `yaml:"provider"` // Model provider or auto

	// Existing fields (manual configuration)
	Name string `yaml:"name"`
	// Distinguish a literal ID (including an Ollama tag named like GLM Flash)
	// from the inherited value filled in by DefaultConfig.
	nameExplicit         bool
	Temperature          float32 `yaml:"temperature"`
	MaxOutputTokens      int32   `yaml:"max_output_tokens"`
	MaxToolArgumentBytes int     `yaml:"max_tool_argument_bytes,omitempty"` // 0 = 1 MiB per tool call; increase for large file writes
	// Custom API endpoint override (optional)
	// If set, overrides the default BaseURL for the model
	CustomBaseURL string `yaml:"custom_base_url"`

	// Extended Thinking (Anthropic API feature)
	EnableThinking bool  `yaml:"enable_thinking"` // Enable extended thinking mode
	ThinkingBudget int32 `yaml:"thinking_budget"` // Max tokens for thinking (0 = disabled)
	// ThinkingMode is the user's INTENT for reasoning, applied per-request by the
	// router (and per-agent by the runner) — NOT a static client flag:
	//   auto (default) — think when the task is hard, skip when it's easy
	//                    (the router decides from task complexity; sub-agents
	//                    decide from their type). This is the "applied during
	//                    work, not in settings" behavior.
	//   on            — force reasoning every turn (a floored budget).
	//   off           — disable optional reasoning; GLM-5.3 uses low effort.
	// Empty resolves to "auto" (see ResolveThinkingMode).
	ThinkingMode string `yaml:"thinking_mode"`
	// ReasoningEffort overrides adaptive budgets on GLM-5.3 models.
	ReasoningEffort string `yaml:"reasoning_effort,omitempty"`

	// Fallback providers to try when the primary provider fails
	FallbackProviders []string `yaml:"fallback_providers"`

	// Maximum number of clients kept in the connection pool (default: 5)
	MaxPoolSize int `yaml:"max_pool_size"`

	// ForceWeakOptimizations applies weak-tier agent behavior (lower self-review
	// threshold, weak-model guidance injection, re-injection after compaction)
	// regardless of the model's inferred capability tier. Useful for Strong-tier
	// models that still benefit from extra safeguards, e.g. GLM 5.x in complex
	// multi-step tasks where stronger self-review reduces silent errors.
	ForceWeakOptimizations bool `yaml:"force_weak_optimizations,omitempty"`
}

// ToolsConfig holds tool-related settings.
type ToolsConfig struct {
	// DeferredSchemas publishes a fixed small tool set with discovery/dispatch.
	// On by default since GLM and DeepSeek passed live coding evals with it.
	// No omitempty: an explicit false must survive a save.
	DeferredSchemas bool `yaml:"deferred_schemas"`
	// DisableSkillShellExecution renders a policy marker in place of dynamic
	// SKILL.md shell context. Applied at startup and inherited by sub-agents.
	DisableSkillShellExecution bool                   `yaml:"disable_skill_shell_execution,omitempty"`
	Timeout                    time.Duration          `yaml:"timeout"`
	ModelRoundTimeout          time.Duration          `yaml:"model_round_timeout"` // Hard timeout for a single model round.
	Bash                       BashConfig             `yaml:"bash"`
	DeltaCheck                 DeltaCheckConfig       `yaml:"delta_check"`
	SmartValidation            SmartValidationConfig  `yaml:"smart_validation"`
	AllowSecretPaths           []string               `yaml:"allow_secret_paths,omitempty"` // User-only credential-location exceptions (absolute paths)
	AllowedDirs                []string               `yaml:"allowed_dirs"`                 // Additional allowed directories (besides workDir)
	Formatters                 map[string]string      `yaml:"formatters"`                   // ext → command, e.g. {".py": "black"}
	ProactiveContext           ProactiveContextConfig `yaml:"proactive_context"`            // Auto-append related files to Read results.

	// ToolBudget caps the number of tool calls a hosted model can issue per
	// user turn before the executor synthesizes "budget reached" responses
	// and forces the model to finalize. 0 disables the cap; values <10 are
	// clamped up by the executor. Loading accepts the historical YAML key.
	// The guard covers every hosted provider family.
	// Ollama stays uncapped because it consumes local compute. Default: 40.
	ToolBudget int `yaml:"tool_budget"`

	// RequireReadBeforeEdit enforces the "model must Read before Edit"
	// invariant at tool level. When true (default), Edit returns an error
	// if the target file has no active read record — prevents blind edits
	// based on grep/glob snippets. Disable for workflows that programma-
	// tically edit without prior inspection.
	RequireReadBeforeEdit bool `yaml:"require_read_before_edit"`
}

// ProactiveContextConfig controls auto-inclusion of sibling/test files
// when the agent reads a source file. Mimics Claude Code's "already-knows-
// the-neighbourhood" feel without requiring explicit tool calls per file.
type ProactiveContextConfig struct {
	Enabled         bool `yaml:"enabled"`            // Append related-files block to Read results (default: true)
	MaxFiles        int  `yaml:"max_files"`          // How many sibling/related files to include (default: 3)
	MaxLinesPerFile int  `yaml:"max_lines_per_file"` // Preview length per related file (default: 40)
}

// BashConfig holds bash tool settings.
type BashConfig struct {
	Sandbox         bool     `yaml:"sandbox"`
	AllowNetwork    bool     `yaml:"allow_network"`
	RequireSandbox  bool     `yaml:"require_sandbox"`
	BlockedCommands []string `yaml:"blocked_commands"`
}

// DeltaCheckConfig controls lightweight post-edit verification.
type DeltaCheckConfig struct {
	Enabled    bool          `yaml:"enabled"`     // Enable/disable automatic delta-check after mutating tools
	Timeout    time.Duration `yaml:"timeout"`     // Per-check timeout
	WarnOnly   bool          `yaml:"warn_only"`   // If true, report failures but do not block further mutating operations
	MaxModules int           `yaml:"max_modules"` // Maximum distinct module roots to check per cycle
}

// SmartValidationConfig controls semantic validators, context enrichment, and self-review.
type SmartValidationConfig struct {
	Enabled             bool `yaml:"enabled"`               // Enable semantic validators and context enrichment (default: true)
	SelfReviewThreshold int  `yaml:"self_review_threshold"` // Mutated file count that triggers self-review (default: 4, 0=disabled)
}

// UIConfig holds UI-related settings.
type UIConfig struct {
	Keybindings         string `yaml:"keybindings"`   // claude (default) or gokin (original shortcuts)
	StreamOutput        bool   `yaml:"stream_output"` // Legacy/reserved; responses currently always stream
	MarkdownRendering   bool   `yaml:"markdown_rendering"`
	ShowToolCalls       bool   `yaml:"show_tool_calls"`
	ShowTokenUsage      bool   `yaml:"show_token_usage"`
	Theme               string `yaml:"theme"`         // Legacy-stable field; only "dark" (Graphite + violet) is currently applied
	ShowWelcome         bool   `yaml:"show_welcome"`  // Show welcome message on first launch
	HintsEnabled        bool   `yaml:"hints_enabled"` // Show contextual hints for features
	CompactMode         bool   `yaml:"compact_mode"`
	ReducedMotion       bool   `yaml:"reduced_motion"`       // Use static activity indicators and instant auto-scroll
	Bell                bool   `yaml:"bell"`                 // Terminal bell on prompts (default: true)
	NativeNotifications bool   `yaml:"native_notifications"` // macOS Notification Center (default: false)

	// LastSeenVersion is the gokin build the user launched most recently.
	// On startup, App.Run compares it to the current build's version
	// (config.Version, set via ldflags); when they differ the TUI shows
	// a one-line "↑ Upgraded from X to Y — /whats-new for details" banner
	// and writes the current version back. Empty for fresh installs.
	LastSeenVersion string `yaml:"last_seen_version,omitempty"`
}

// ContextConfig holds context management settings.
type ContextConfig struct {
	MaxInputTokens       int            `yaml:"max_input_tokens"`        // 0 = use model default
	ModelWindows         map[string]int `yaml:"model_windows,omitempty"` // provider/model, in tokens
	RuntimeWindow        int            `yaml:"-"`                       // one process only, never written by settings or login
	WarningThreshold     float64        `yaml:"warning_threshold"`       // 0.8 = warn at 80%
	SummarizationRatio   float64        `yaml:"summarization_ratio"`     // 0.5 = summarize to 50%
	ToolResultMaxChars   int            `yaml:"tool_result_max_chars"`   // Max chars for tool results
	AutoCompactThreshold float64        `yaml:"auto_compact_threshold"`  // 0.75 = compact at 75% usage
	EnableAutoSummary    bool           `yaml:"enable_auto_summary"`     // Enable auto-summarization
}

// PermissionConfig holds permission system settings.
type PermissionConfig struct {
	Enabled       bool              `yaml:"enabled"`        // Enable/disable permission system
	DefaultPolicy string            `yaml:"default_policy"` // Default policy: "allow", "ask", "deny"
	Rules         map[string]string `yaml:"rules"`          // Per-tool rules
	// DontAsk is a process-local runtime mode: prompt-required calls are denied
	// immediately while explicit allows remain usable. CLI wiring sets it after
	// loading configuration; it is never persisted accidentally.
	DontAsk bool `yaml:"-"`
	// PromptTimeoutSeconds bounds how long an interactive permission prompt
	// waits for a response. >0 = that many seconds; 0 = default (300 = 5m, also
	// the value old configs without this field get); <0 = NO timeout (wait
	// indefinitely with periodic reminders, until you answer or press Esc) —
	// handy for "give a direction and walk away" without the request expiring.
	PromptTimeoutSeconds int `yaml:"prompt_timeout_seconds"`
	// QuestionTimeoutSeconds bounds how long an ask_user question waits for a
	// response. Same semantics as PromptTimeoutSeconds: >0 = that many seconds;
	// 0 = default (600 = 10m, also the value old configs without this field get);
	// <0 = NO timeout (wait indefinitely with periodic reminders, until you
	// answer or press Esc). The default is longer than the permission timeout
	// because a clarifying question often needs thought/research before you can
	// answer — the old hardcoded 5m cut that short and the agent continued
	// without the answer.
	QuestionTimeoutSeconds int `yaml:"question_timeout_seconds"`
}

// PlanConfig holds plan mode settings.
type PlanConfig struct {
	Enabled                      bool                   `yaml:"enabled"`                         // Enable/disable plan mode
	RequireApproval              bool                   `yaml:"require_approval"`                // Require user approval before execution
	AutoDetect                   bool                   `yaml:"auto_detect"`                     // Auto-trigger planning for complex tasks
	ClearContext                 bool                   `yaml:"clear_context"`                   // Clear context before plan execution
	DelegateSteps                bool                   `yaml:"delegate_steps"`                  // Run each step in isolated sub-agent
	WorkspaceIsolation           bool                   `yaml:"workspace_isolation"`             // Use isolated workspaces for safe read-only sub-agents
	AbortOnStepFailure           bool                   `yaml:"abort_on_step_failure"`           // Stop plan on step failure
	PlanningTimeout              time.Duration          `yaml:"planning_timeout"`                // Timeout for LLM plan generation (0 = model-round timeout)
	DefaultStepTimeout           time.Duration          `yaml:"default_step_timeout"`            // Default timeout per step (0 = dynamic agent budget)
	UseLLMExpansion              bool                   `yaml:"use_llm_expansion"`               // Use LLM for dynamic plan expansion
	Algorithm                    string                 `yaml:"algorithm"`                       // Tree search algorithm: beam, mcts, astar
	RequireExpectedArtifactPaths bool                   `yaml:"require_expected_artifact_paths"` // Fail-closed completion when mutating step has no explicit artifact paths
	VerifyPolicy                 PlanVerifyPolicyConfig `yaml:"verify_policy"`                   // Verification command safety policy
}

// PlanVerifyPolicyConfig controls safety filtering for plan step verify_commands.
type PlanVerifyPolicyConfig struct {
	Enabled                   bool                                     `yaml:"enabled"`                     // Enable policy filtering
	RequireVerificationIntent bool                                     `yaml:"require_verification_intent"` // Require command to look like validation/test/build/lint/check
	AllowContains             []string                                 `yaml:"allow_contains"`              // Optional allowlist markers (substring match)
	DenyContains              []string                                 `yaml:"deny_contains"`               // Denylist markers (substring match)
	Profiles                  map[string]PlanVerifyPolicyProfileConfig `yaml:"profiles"`                    // Per-stack overrides (go,node,python,rust,java,cmake,bazel,make,php,default)
}

// PlanVerifyPolicyProfileConfig overrides policy markers for a stack profile.
type PlanVerifyPolicyProfileConfig struct {
	AllowContains []string `yaml:"allow_contains"` // Additional allowlist markers
	DenyContains  []string `yaml:"deny_contains"`  // Additional denylist markers
}

// DoneGateConfig holds hard finalization gate settings.
type DoneGateConfig struct {
	Enabled         bool          `yaml:"enabled"`           // Enable/disable done-gate enforcement
	Mode            string        `yaml:"mode"`              // Gate mode: normal or strict
	FailClosed      bool          `yaml:"fail_closed"`       // Block finalization if no checks can be prepared
	CheckTimeout    time.Duration `yaml:"check_timeout"`     // Timeout per verification check
	AutoFixAttempts int           `yaml:"auto_fix_attempts"` // Number of autonomous fix rounds before blocking
}

// HooksConfig holds hooks system settings.
type HooksConfig struct {
	Enabled           bool         `yaml:"enabled"`            // Enable/disable hooks
	TrustedWorkspaces []string     `yaml:"trusted_workspaces"` // Exact workspace roots allowed to load .gokin/hooks.yaml
	Hooks             []HookConfig `yaml:"hooks"`              // List of trusted user-config hooks
}

// HookConfig represents a single hook configuration.
type HookConfig struct {
	Name        string `yaml:"name"`          // Human-readable name
	Type        string `yaml:"type"`          // Hook type: pre_tool, post_tool, on_error, on_start, on_exit
	ToolName    string `yaml:"tool_name"`     // Tool to trigger on (empty = all)
	Command     string `yaml:"command"`       // Shell command to execute
	Enabled     bool   `yaml:"enabled"`       // Whether hook is active
	Condition   string `yaml:"condition"`     // Condition: always, if_previous_success, if_previous_failure
	FailOnError bool   `yaml:"fail_on_error"` // When true and hook fails, cancel tool execution
	DependsOn   string `yaml:"depends_on"`    // Name of another hook that must complete first
}

// WebConfig holds web tool settings.
type WebConfig struct {
	SearchProvider string `yaml:"search_provider"` // Search provider: "serpapi", "google"
	SearchAPIKey   string `yaml:"search_api_key"`  // API key for search provider
	GoogleCX       string `yaml:"google_cx"`       // Google Custom Search Engine ID
	// GLMSearch one-flag-enables the GLM Coding Plan web search: gokin auto-adds
	// the first-party web_search_prime MCP server (api.z.ai/api/mcp/web_search_prime/mcp)
	// wired to the stored GLM key — no manual MCP config, no duplicated key. Works
	// even when mcp.enabled is false (the flag IS the opt-in). Boot-wired.
	GLMSearch bool `yaml:"glm_search"`
}

// SessionConfig holds session persistence settings.
type SessionConfig struct {
	Enabled      bool          `yaml:"enabled"`       // Enable session persistence
	SaveInterval time.Duration `yaml:"save_interval"` // Auto-save interval (default: 2m)
	AutoLoad     bool          `yaml:"auto_load"`     // Auto-load last session on startup
}

// SessionMemoryConfig holds automatic session memory extraction settings.
type SessionMemoryConfig struct {
	Enabled                 bool `yaml:"enabled"`                    // Enable session memory extraction
	MinTokensToInit         int  `yaml:"min_tokens_to_init"`         // Tokens before first extraction (default: 10000)
	MinTokensBetweenUpdates int  `yaml:"min_tokens_between_updates"` // Token delta for re-extraction (default: 5000)
	ToolCallsBetweenUpdates int  `yaml:"tool_calls_between_updates"` // Tool calls before re-extraction (default: 3)
}

// MemoryConfig holds memory system settings.
type MemoryConfig struct {
	Enabled     bool `yaml:"enabled"`      // Enable/disable memory system
	MaxEntries  int  `yaml:"max_entries"`  // Maximum number of memory entries
	AutoInject  bool `yaml:"auto_inject"`  // Auto-inject memories into model context
	AllowGlobal bool `yaml:"allow_global"` // Explicit opt-in to user-wide, cross-project memory
}

// LoggingConfig holds logging settings.
type LoggingConfig struct {
	Level string `yaml:"level"` // Logging level: debug, info, warn, error
}

// AuditConfig holds audit log settings.
type AuditConfig struct {
	Enabled       bool `yaml:"enabled"`        // Enable/disable audit logging
	MaxEntries    int  `yaml:"max_entries"`    // Maximum entries per session
	MaxResultLen  int  `yaml:"max_result_len"` // Maximum result length to store
	RetentionDays int  `yaml:"retention_days"` // Days to retain audit logs
}

// RateLimitConfig holds rate limiting settings.
type RateLimitConfig struct {
	Enabled           bool  `yaml:"enabled"`             // Enable/disable rate limiting
	RequestsPerMinute int   `yaml:"requests_per_minute"` // Max requests per minute
	TokensPerMinute   int64 `yaml:"tokens_per_minute"`   // Max tokens per minute
	BurstSize         int   `yaml:"burst_size"`          // Burst size for rate limiting
}

// CacheConfig holds search cache settings.
type CacheConfig struct {
	Enabled  bool          `yaml:"enabled"`  // Enable/disable caching
	Capacity int           `yaml:"capacity"` // Maximum cache entries
	TTL      time.Duration `yaml:"ttl"`      // Time to live for cache entries
}

// WatcherConfig holds file watcher settings.
type WatcherConfig struct {
	Enabled    bool `yaml:"enabled"`     // Enable/disable file watching
	DebounceMs int  `yaml:"debounce_ms"` // Debounce time in milliseconds
	MaxWatches int  `yaml:"max_watches"` // Maximum number of watched paths
}

// DiffPreviewConfig holds diff preview settings.
type DiffPreviewConfig struct {
	Enabled bool `yaml:"enabled"` // Enable/disable diff preview for write/edit operations
}

// MCPConfig holds MCP (Model Context Protocol) settings.
type MCPConfig struct {
	Enabled             bool              `yaml:"enabled"`               // Enable/disable MCP support
	Servers             []MCPServerConfig `yaml:"servers"`               // MCP server configurations
	HealthCheckInterval time.Duration     `yaml:"health_check_interval"` // Interval for health checks (0 = disabled)
}

// MCPServerConfig holds configuration for a single MCP server.
type MCPServerConfig struct {
	Name        string            `yaml:"name"`              // Unique identifier
	Transport   string            `yaml:"transport"`         // "stdio", "http" or "sse"
	Command     string            `yaml:"command,omitempty"` // For stdio: command to run
	Args        []string          `yaml:"args,omitempty"`    // For stdio: command arguments
	Env         map[string]string `yaml:"env,omitempty"`     // Additional env vars (supports ${VAR})
	URL         string            `yaml:"url,omitempty"`     // For http: server URL
	Headers     map[string]string `yaml:"headers,omitempty"` // For http: custom headers
	OAuth       *mcpauth.Config   `yaml:"oauth,omitempty"`
	AutoConnect bool              `yaml:"auto_connect"`          // Connect on startup
	Timeout     time.Duration     `yaml:"timeout,omitempty"`     // Request timeout
	MaxRetries  int               `yaml:"max_retries,omitempty"` // Retry count
	RetryDelay  time.Duration     `yaml:"retry_delay,omitempty"` // Between retries
	ToolPrefix  string            `yaml:"tool_prefix,omitempty"` // Prefix for tool names

	// PermissionLevel is the risk level applied to every tool exposed by this
	// server: "low" (never asks), "medium" (asks in caution mode, default),
	// "high" (always asks). Use "high" for untrusted 3rd-party servers so the
	// user sees a prompt before any tool runs; "low" for servers you fully
	// trust (e.g., an internal RAG service).
	//
	// Backwards compatibility: configs written before Sprint 11 (v0.69) have
	// no `permission_level` field. They parse as empty string, and
	// permission.ParseRiskLevel("") returns RiskMedium (same as the built-in
	// default for unknown tools). This preserves existing behavior for old
	// configs while letting users opt into tighter permissions per server.
	PermissionLevel string `yaml:"permission_level,omitempty"`

	// AllowedTools, when non-empty, whitelists the server tools exposed to
	// the model (raw names, before ToolPrefix). Everything else is hidden.
	AllowedTools []string `yaml:"allowed_tools,omitempty"`

	// Paused suppresses auto-connect without removing the server config.
	// Set by /mcp pause; cleared by /mcp resume.
	Paused bool `yaml:"paused,omitempty"`
}

// UpdateConfig holds self-update settings.
type UpdateConfig struct {
	Enabled           bool          `yaml:"enabled"`            // Enable/disable auto-update system
	AutoCheck         bool          `yaml:"auto_check"`         // Check for updates on startup
	CheckInterval     time.Duration `yaml:"check_interval"`     // Interval between automatic checks
	AutoDownload      bool          `yaml:"auto_download"`      // Auto-download updates (not install)
	IncludePrerelease bool          `yaml:"include_prerelease"` // Include beta/rc versions
	Channel           string        `yaml:"channel"`            // Update channel: stable, beta, nightly
	GitHubRepo        string        `yaml:"github_repo"`        // GitHub repo for updates
	MaxBackups        int           `yaml:"max_backups"`        // Max backup versions to keep
	VerifyChecksum    bool          `yaml:"verify_checksum"`    // Verify downloaded file checksums
	NotifyOnly        bool          `yaml:"notify_only"`        // Only notify, don't prompt to install
	Timeout           time.Duration `yaml:"timeout"`            // HTTP request timeout (default: 30s)
}

// Thinking modes — the user's reasoning INTENT, resolved per-request/per-agent.
const (
	ThinkingModeAuto = "auto" // router/runner decide by task complexity / agent type
	ThinkingModeOn   = "on"   // force reasoning every turn
	ThinkingModeOff  = "off"  // never reason
)

// ResolveThinkingMode normalizes a configured mode, defaulting empty/unknown to
// "auto" so an old config (no thinking_mode key) gets the adaptive behavior.
func ResolveThinkingMode(mode string) string {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case ThinkingModeOn:
		return ThinkingModeOn
	case ThinkingModeOff:
		return ThinkingModeOff
	default:
		return ThinkingModeAuto
	}
}

// DefaultConfig returns the default configuration. GLM (Z.AI) is the default
// provider — glm-5.3-flash has a 1M context window and always-on reasoning with
// low/high/max effort. The client preserves unsigned thinking and stable
// request prefixes for provider-managed caching. The BaseURL is derived from the provider
// at client construction (DefaultGLMBaseURL). Switch via /model or /provider.
func DefaultConfig() *Config {
	return &Config{
		API: APIConfig{
			Backend: "glm",
			Retry: RetryConfig{
				MaxRetries: DefaultMaxRetries,
				RetryDelay: DefaultRetryDelay,
			},
		},
		Model: ModelConfig{
			Name:            DefaultGLMModel, // Matches default backend "glm"
			Temperature:     1.0,
			MaxOutputTokens: 65536,  // GLM headroom (profile max 131072) — avoids the max_tokens truncation a 32K cap caused
			EnableThinking:  false,  // legacy static flag — overridden per-request by ThinkingMode/router
			ThinkingBudget:  0,      // 0 = use the per-request/per-agent computed budget
			ThinkingMode:    "auto", // think when hard, skip when easy — applied during work, not a manual toggle
			MaxPoolSize:     5,      // Default pool size
		},
		Engine: EngineConfig{
			Mode: "auto",
			REPL: REPLConfig{
				CellTimeout:      30 * time.Second,
				MaxCodeBytes:     64 * 1024,
				MaxResponseBytes: 1024 * 1024,
				MaxMemoryBytes:   256 * 1024 * 1024,
			},
		},
		Tools: ToolsConfig{
			DeferredSchemas:   true,
			Timeout:           2 * time.Minute,
			ModelRoundTimeout: DefaultModelRoundTimeout,
			Bash: BashConfig{
				Sandbox:         true,
				BlockedCommands: []string{"rm -rf /", "mkfs"},
			},
			DeltaCheck: DeltaCheckConfig{
				Enabled:    true,
				Timeout:    90 * time.Second,
				WarnOnly:   false,
				MaxModules: 8,
			},
			SmartValidation: SmartValidationConfig{
				Enabled:             true,
				SelfReviewThreshold: 4,
			},
			ProactiveContext: ProactiveContextConfig{
				Enabled:         true,
				MaxFiles:        3,
				MaxLinesPerFile: 40,
			},
			ToolBudget:            40,
			RequireReadBeforeEdit: true,
		},
		UI: UIConfig{
			Keybindings:       "claude",
			StreamOutput:      true,
			MarkdownRendering: true,
			ShowToolCalls:     true,
			ShowTokenUsage:    true,
			Theme:             "dark",
			ShowWelcome:       true,
			HintsEnabled:      true,
			Bell:              true,
		},
		Context: ContextConfig{
			MaxInputTokens:     0,     // Use model default
			WarningThreshold:   0.8,   // Warn at 80%
			SummarizationRatio: 0.5,   // Summarize to 50%
			ToolResultMaxChars: 10000, // 10k chars max for tool results
			EnableAutoSummary:  true,  // Enable auto-summarization
		},
		Permission: PermissionConfig{
			Enabled:                true, // Enable permission system by default
			DefaultPolicy:          "ask",
			PromptTimeoutSeconds:   300, // 5m; set <0 to wait indefinitely
			QuestionTimeoutSeconds: 600, // 10m; set <0 to wait indefinitely
			Rules: map[string]string{
				"read":                 "allow",
				"glob":                 "allow",
				"grep":                 "allow",
				"go_to_definition":     "allow",
				"find_references":      "allow",
				"tree":                 "allow",
				"diff":                 "allow",
				"env":                  "allow",
				"list_dir":             "allow",
				"todo":                 "allow",
				"update_scratchpad":    "allow",
				"git_status":           "allow",
				"git_log":              "allow",
				"git_diff":             "allow",
				"git_blame":            "allow",
				"review_changes":       "allow",
				"history_search":       "allow",
				"repl_exec":            "allow",
				"harness":              "ask",
				"tools_list":           "allow",
				"tool_search":          "allow",
				"use_tool":             "ask", // Authorization belongs to the resolved target.
				"skill":                "allow",
				"task_output":          "allow",
				"task_stop":            "allow",
				"web_fetch":            "allow",
				"web_search":           "allow",
				"ask_user":             "allow",
				"memory":               "allow",
				"kill_shell":           "allow",
				"enter_plan_mode":      "allow",
				"update_plan_progress": "allow",
				"get_plan_status":      "allow",
				"exit_plan_mode":       "allow",
				"write":                "ask",
				"edit":                 "ask",
				"bash":                 "ask",
				"ssh":                  "ask", // SSH requires approval
			},
		},
		Plan: PlanConfig{
			Enabled:                      false, // Start in Normal mode; Shift+Tab enters Plan
			RequireApproval:              true,  // Require approval when enabled
			AutoDetect:                   true,  // Auto-trigger planning for complex tasks
			ClearContext:                 true,  // Clear context before plan execution
			DelegateSteps:                true,  // Run each step in isolated sub-agent
			WorkspaceIsolation:           true,  // Isolate safe read-only sub-agents in temp workspaces
			AbortOnStepFailure:           false, // Continue by default on step failure
			PlanningTimeout:              0,     // Follow tools.model_round_timeout unless explicitly overridden
			UseLLMExpansion:              true,
			Algorithm:                    "beam", // Tree search algorithm: beam, mcts, astar
			RequireExpectedArtifactPaths: false,
			VerifyPolicy: PlanVerifyPolicyConfig{
				Enabled:                   true,
				RequireVerificationIntent: true,
				AllowContains:             []string{},
				DenyContains: []string{
					"rm -", "rm -rf", " mv ", " cp ", " chmod ", " chown ", "sudo ",
					"mkfs", " dd ", "git reset", "git clean", "git checkout --",
					"git commit", "git push", "git stash", "npm install", "npm i ",
					"pnpm add", "yarn add", "pip install", "go get ", "cargo add ",
					"brew install", "apt install", "apk add", "dnf install", "pacman -s",
					"curl |", "wget |",
				},
				Profiles: map[string]PlanVerifyPolicyProfileConfig{
					"default": {AllowContains: []string{"check", "verify", "test", "lint", "build", "validate", "git diff --check", "git status", "git rev-parse"}},
					"go":      {AllowContains: []string{"go test", "go vet", "go build", "golangci-lint"}},
					"node":    {AllowContains: []string{"npm test", "pnpm test", "yarn test", "bun test", "eslint", "tsc", "vitest", "jest"}},
					"python":  {AllowContains: []string{"pytest", "ruff", "mypy", "python -m"}},
					"rust":    {AllowContains: []string{"cargo test", "cargo check", "cargo clippy", "cargo build"}},
					"java":    {AllowContains: []string{"mvn test", "mvn verify", "gradle test", "gradle check"}},
					"cmake":   {AllowContains: []string{"cmake --build", "ctest"}},
					"bazel":   {AllowContains: []string{"bazel test", "bazel build"}},
					"make":    {AllowContains: []string{"make test", "make check", "make verify"}},
					"php":     {AllowContains: []string{"composer validate", "phpunit", "phpstan"}},
				},
			},
		},
		DoneGate: DoneGateConfig{
			Enabled:         true,            // Enabled by default
			Mode:            "strict",        // Strict by default: stronger checks and fail-closed behavior
			FailClosed:      true,            // Never finalize if checks cannot be prepared
			CheckTimeout:    3 * time.Minute, // Per-check timeout
			AutoFixAttempts: 2,               // Retry with autonomous fixes up to 2 times
		},
		Hooks: HooksConfig{
			Enabled:           false, // Disabled by default
			TrustedWorkspaces: []string{},
			Hooks:             []HookConfig{},
		},
		Web: WebConfig{
			SearchProvider: "serpapi", // Default to SerpAPI
		},
		Session: SessionConfig{
			Enabled:      true,            // Enabled by default
			SaveInterval: 2 * time.Minute, // Save every 2 minutes
			AutoLoad:     true,            // Auto-load last session on startup
		},
		Memory: MemoryConfig{
			Enabled:     true,  // Enabled by default
			MaxEntries:  1000,  // Max 1000 entries
			AutoInject:  true,  // Auto-inject into model context
			AllowGlobal: false, // Safe default: never share memory across repositories
		},
		Logging: LoggingConfig{
			Level: "warn", // Default to warn level
		},
		Audit: AuditConfig{
			Enabled:       true,  // Enabled by default
			MaxEntries:    10000, // Max 10k entries per session
			MaxResultLen:  1000,  // Truncate results to 1k chars
			RetentionDays: 30,    // Keep logs for 30 days
		},
		RateLimit: RateLimitConfig{
			Enabled:           true,    // Enabled by default
			RequestsPerMinute: 60,      // 60 requests/min
			TokensPerMinute:   1000000, // 1M tokens/min
			BurstSize:         10,      // Allow burst of 10 requests
		},
		Cache: CacheConfig{
			Enabled:  true,            // Enabled by default
			Capacity: 100,             // 100 entries
			TTL:      5 * time.Minute, // 5 minute TTL
		},
		SessionMemory: SessionMemoryConfig{
			Enabled:                 true,  // Auto-summarize the session into memory by default
			MinTokensToInit:         10000, // First extraction after ~10K tokens
			MinTokensBetweenUpdates: 5000,  // Re-extract every ~5K new tokens
			ToolCallsBetweenUpdates: 3,     // …or every 3 tool calls
		},
		Watcher: WatcherConfig{
			Enabled:    false, // Disabled by default (can be enabled if needed)
			DebounceMs: 500,   // 500ms debounce
			MaxWatches: 1000,  // Max 1000 watched paths
		},
		DiffPreview: DiffPreviewConfig{
			Enabled: false, // Disabled by default — no approval prompt on write/edit
		},
		MCP: MCPConfig{
			Enabled:             false, // Disabled by default
			Servers:             []MCPServerConfig{},
			HealthCheckInterval: 30 * time.Second, // Check every 30s when MCP is enabled
		},
		Update: UpdateConfig{
			Enabled:           true,             // Enabled by default
			AutoCheck:         true,             // Check on startup
			CheckInterval:     24 * time.Hour,   // Check once per day
			AutoDownload:      false,            // Require manual download
			IncludePrerelease: false,            // Only stable releases
			Channel:           "stable",         // Stable channel
			GitHubRepo:        "ginkida/gokin",  // Canonical upstream — assets `gokin-<os>-<arch>.tar.gz` are published on each release
			MaxBackups:        3,                // Keep 3 backups
			VerifyChecksum:    true,             // Always verify checksums
			NotifyOnly:        false,            // Allow prompting for install
			Timeout:           30 * time.Second, // HTTP request timeout
		},
		Completion: CompletionConfig{
			EvidenceFooter: true,
		},
	}
}
