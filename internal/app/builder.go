package app

import (
	"context"
	"crypto/sha256"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"gokin/internal/agent"
	"gokin/internal/audit"
	"gokin/internal/cache"
	"gokin/internal/chat"
	"gokin/internal/claudesources"
	"gokin/internal/client"
	"gokin/internal/codeintel"
	"gokin/internal/commands"
	"gokin/internal/config"
	appcontext "gokin/internal/context"
	"gokin/internal/git"
	"gokin/internal/gitexec"
	"gokin/internal/harness"
	"gokin/internal/hooks"
	"gokin/internal/lifecycle"
	"gokin/internal/logging"
	"gokin/internal/loops"
	"gokin/internal/lsp"
	"gokin/internal/mcp"
	"gokin/internal/memory"
	"gokin/internal/permission"
	"gokin/internal/plan"
	"gokin/internal/plugins"
	"gokin/internal/ratelimit"
	"gokin/internal/repl"
	"gokin/internal/router"
	"gokin/internal/security"
	"gokin/internal/tasks"
	"gokin/internal/tools"
	"gokin/internal/toolschema"
	"gokin/internal/toolusage"
	"gokin/internal/ui"
	"gokin/internal/undo"
	"gokin/internal/watcher"

	"google.golang.org/genai"
)

// Builder provides a fluent interface for constructing App instances.
// This breaks up the massive New() function and makes dependency injection clearer.
type Builder struct {
	cfg                   *config.Config
	workDir               string
	ctx                   context.Context
	cancel                context.CancelFunc
	options               BuildOptions
	bashSandbox           *security.SandboxPolicy
	restoreActiveWorktree func(context.Context) (string, error)

	// Git snapshots belong to this builder's startup batch, never the App.
	gitProbes *git.StartupProbes

	// Optional components (nil means not configured)
	configDir        string
	configDirErr     error
	mainClient       client.Client
	registry         *tools.Registry
	executor         *tools.Executor
	readTracker      *tools.FileReadTracker
	writeTracker     *tools.FileWriteTracker
	session          *chat.Session
	tuiModel         *ui.Model
	projectInfo      *appcontext.ProjectInfo
	projectMemory    *appcontext.ProjectMemory
	promptBuilder    *appcontext.PromptBuilder
	contextManager   *appcontext.ContextManager
	permManager      *permission.Manager
	planManager      *plan.Manager
	hooksManager     *hooks.Manager
	fileCommands     []*commands.FileCommand
	taskManager      *tasks.Manager
	undoManager      *undo.Manager
	agentRunner      *agent.Runner
	commandHandler   *commands.Handler
	searchCache      *cache.SearchCache
	rateLimiter      *ratelimit.Limiter
	auditLogger      *audit.Logger
	fileWatcher      *watcher.Watcher
	taskRouter       *router.Router
	taskOrchestrator *TaskOrchestrator // Unified Task Orchestrator

	// Phase 5: Agent System Improvements (6→10)
	agentTypeRegistry *agent.AgentTypeRegistry
	strategyOptimizer *agent.StrategyOptimizer
	metaAgent         *agent.MetaAgent
	coordinator       *agent.Coordinator

	// Phase 6: Tree Planner
	treePlanner *agent.TreePlanner

	// Phase 7: Delegation Metrics (adaptive delegation rules)
	delegationMetrics *agent.DelegationMetrics

	// Phase 2: Learning infrastructure
	sharedMemory    *agent.SharedMemory
	memStore        *memory.Store
	projectLearning *memory.ProjectLearning
	exampleStore    *memory.ExampleStore
	errorStore      *memory.ErrorStore
	promptOptimizer *agent.PromptOptimizer
	smartRouter     *router.SmartRouter

	// Session persistence
	sessionManager *chat.SessionManager

	// MCP (Model Context Protocol)
	mcpManager             *mcp.Manager
	mcpConnectSummary      string // Deferred UI summary of initial MCP connect results
	pluginStartupRefresh   func(context.Context) (plugins.StartupReport, error)
	pluginStartupSummary   string
	pluginAutoUpdater      *pluginAutoUpdater
	pluginCommandUpdater   *pluginAutoUpdater
	contextAgent           *appcontext.ContextAgent
	codeIntelProvider      codeintel.ReadOnlyProvider
	lspManager             *lsp.Manager
	replManager            hybridRuntime
	harnessStore           *harness.Store
	replDetector           func(context.Context, string) repl.Availability
	replFactory            func(repl.Options) (hybridRuntime, error)
	replOpener             func(context.Context, repl.Options) (hybridRuntime, repl.Availability)
	replPreflight          func(string) repl.Availability
	deferredHybrid         *deferredHybridInit
	replCapabilityDisabled bool

	// Loops (autonomous recurring tasks, v0.81+). Initialized late in
	// the build pipeline so the home-dir lookup happens once.
	loopManager *loops.Manager
	loopMemory  *loops.MemoryWriter

	// Context Predictor (predictive file loading)
	contextPredictor *appcontext.ContextPredictor

	// Model capability (inferred from provider/model name)
	modelCapability *router.ModelCapability

	// Session Memory (automatic conversation summary)
	sessionMemory *appcontext.SessionMemoryManager
	workingMemory *appcontext.WorkingMemoryManager

	// For error collection during build
	buildErrors []error
	mu          sync.Mutex

	// Cached app instance (created once, reused)
	cachedApp *App

	// MCP startup race coordination. The MCP manager is created early in
	// initIntegrations and starts receiving tools/list_changed notifications
	// as soon as clients connect — but the App that SyncMCPToolsForServer
	// needs doesn't exist until assembleApp runs later in wireDependencies.
	// Events arriving in that window are queued here and drained once the
	// App is ready.
	mcpDispatchMu          sync.Mutex
	mcpDispatchApp         *App
	mcpPendingToolsChanged []string
}

// BuildOptions controls behavior that must be selected before any application
// components are initialized.
type BuildOptions struct {
	Lifecycle *lifecycle.Trace
	// NonInteractive guarantees that application construction never prompts on
	// stdin, writes human-oriented messages to stdout, or starts an implicit
	// model download. It is intended for headless/automation callers.
	NonInteractive bool
	// SyncDeclaredPlugins reconciles explicitly declared marketplaces/plugins
	// from local/cache sources before discovery, then refreshes remote sources
	// in the background with an app-owned deadline.
	// The CLI enables this; embedding hosts opt in to fetching code and
	// re-running previously accepted command sources.
	SyncDeclaredPlugins bool
	// Bare constructs the minimal Read/Edit/Bash runtime without automatic
	// project instructions, skills, hooks, MCP, memory, or agent discovery.
	Bare bool
	// NoPlugins disables plugin discovery and components, preserving native
	// MCP, skills, hooks, settings and project instructions.
	NoPlugins  bool
	PluginDirs []string
	// AdditionalAgentDirs lists explicitly supplied startup --add-dir locations.
	AdditionalAgentDirs       []string
	ClaudeSessionAgents       agent.ClaudeSessionAgents
	ClaudeSettingSources      claudesources.Selection
	ClaudeFlagHooks           *hooks.ClaudeFlagHooks
	ClaudeWorktreeBaseRef     claudesources.WorktreeBaseRef
	ClaudeWorktreeSettingsDir string
	WorktreeRuntimeKey        string
	CreateSessionWorktree     func(context.Context, string, string) (string, gitexec.CreatedWorktree, error)
	IdentifyActiveWorktree    func(context.Context, gitexec.RegisteredWorktree) (*chat.ActiveWorktree, error)
	ValidateActiveWorktree    func(context.Context, string, *chat.ActiveWorktree) (gitexec.RegisteredWorktree, bool, error)
	BindActiveWorktreeOwner   func(context.Context, string, gitexec.RegisteredWorktree, *chat.ActiveWorktree, gitexec.CreatedWorktree) (gitexec.CreatedWorktree, error)
	ResumeActiveWorktree      bool
	// StartupToolCapabilityAllowed/Denied are an early, deny-only view used to
	// avoid initializing optional runtimes the invocation cannot call. Full
	// validation and executor authority remain ConfigureToolCapability's job
	// after late tools (notably MCP) have registered. A non-nil Allowed slice is
	// exact, including an explicitly empty one.
	StartupToolCapabilityAllowed []string
	StartupToolCapabilityDenied  []string
}

// NewBuilder creates a new Builder with the given config and work directory.
func NewBuilder(cfg *config.Config, workDir string) *Builder {
	return NewBuilderWithOptions(cfg, workDir, BuildOptions{})
}

// NewBuilderWithOptions creates a Builder with explicit startup behavior.
func NewBuilderWithOptions(cfg *config.Config, workDir string, options BuildOptions) *Builder {
	ctx, cancel := context.WithCancel(context.Background())
	options.NoPlugins = options.NoPlugins || os.Getenv("GOKIN_NO_PLUGINS") == "1"
	if cfg != nil {
		options.Bare = options.Bare || cfg.Bare
		if options.Bare {
			cfg.Bare = true
		}
	}

	return &Builder{
		cfg:         cfg,
		workDir:     workDir,
		ctx:         ctx,
		cancel:      cancel,
		options:     options,
		gitProbes:   &git.StartupProbes{},
		buildErrors: make([]error, 0),
	}
}

// Build constructs the App instance, returning any errors encountered.
func (b *Builder) Build() (*App, error) {
	// Register the credentials this process can see before any tool exists:
	// configured provider keys plus credential-named variables inherited from
	// the parent process (e.g. an agent session token when gokin runs under
	// another agent). Every SecretRedactor then scrubs those exact values.
	registerConfigSecrets(b.cfg)
	security.RegisterProcessSecrets()
	// Initialize core components
	b.options.Lifecycle.Phase("config_dir")
	if err := b.initConfigDir(); err != nil {
		b.addError(err)
	}
	// Check allowed directories BEFORE creating tools and validators
	// This ensures permissions are loaded before PathValidator is created
	b.options.Lifecycle.Phase("workspace_policy")
	if err := b.checkAllowedDirs(); err != nil {
		b.addError(err)
	}
	b.options.Lifecycle.Phase("client_init")
	if err := b.initClient(); err != nil {
		b.addError(err)
		return nil, b.finalizeError()
	}
	// Validate Ollama model availability (auto-pull if missing)
	b.options.Lifecycle.Phase("ollama_health")
	if err := b.validateOllamaModel(); err != nil {
		b.addError(err)
		return nil, b.finalizeError()
	}
	b.options.Lifecycle.Phase("tools_init")
	if err := b.initTools(); err != nil {
		b.addError(err)
	}
	b.options.Lifecycle.Phase("session_init")
	if err := b.initSession(); err != nil {
		b.addError(err)
	}
	b.options.Lifecycle.Phase("managers_init")
	if err := b.initManagers(); err != nil {
		b.addError(err)
	}
	if !b.options.Bare && b.hooksManager != nil && b.permManager != nil {
		policy, err := b.hooksManager.ClaudeFileToolPolicy()
		if err != nil {
			b.addError(err)
			return nil, b.finalizeError()
		}
		if len(policy.Rules) != 0 || policy.ManagedOnly || len(policy.Errors) != 0 {
			b.permManager.InstallFileToolPolicy(policy)
		}
	}
	b.options.Lifecycle.Phase("integrations_init")
	if err := b.initIntegrations(); err != nil {
		b.addError(err)
	}
	b.options.Lifecycle.Phase("ui_init")
	if err := b.initUI(); err != nil {
		b.addError(err)
	}
	b.options.Lifecycle.Phase("wire_dependencies")
	if err := b.wireDependencies(); err != nil {
		b.addError(err)
		return nil, b.finalizeError()
	}

	b.options.Lifecycle.Phase("assemble_app")
	application := b.assembleApp()
	application.initializeOutputStyles(b.ctx)
	application.startPluginStartupRefresh(b.pluginStartupRefresh)
	return application, nil
}

// initConfigDir initializes the configuration directory.
func (b *Builder) initConfigDir() error {
	configDir, err := appcontext.GetConfigDir()
	b.configDir = configDir
	b.configDirErr = err
	if err != nil {
		logging.Debug("failed to get config dir", "error", err)
		// Don't fail - continue with optional features disabled
	}
	return nil
}

// checkAllowedDirs checks if additional directories should be allowed
// and prompts the user on first run. This happens BEFORE tool creation
// so that PathValidator gets the correct allowed directories.
func (b *Builder) checkAllowedDirs() error {
	// Skip if allowed_dirs is already configured
	if len(b.cfg.Tools.AllowedDirs) > 0 {
		return nil
	}
	// Automation cannot answer the first-run question. The working directory
	// remains the validator's implicit root; callers may grant more paths via
	// config/flags without mutating persistent config during construction.
	if b.options.NonInteractive {
		return nil
	}

	// Get home directory
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return nil // Skip if we can't get home dir
	}

	dirToAdd := chooseInitialWorkspaceDir(os.Stdin, os.Stdout, b.workDir, homeDir)

	if b.cfg.AddAllowedDir(dirToAdd) {
		logging.Debug("saving config", "path", config.GetConfigPath(), "allowed_dir", dirToAdd)
		if err := b.cfg.Save(); err != nil {
			fmt.Printf("   Failed to save: %s\n", err)
			fmt.Printf("   Directory added only for current session.\n\n")
			logging.Error("failed to save config", "error", err)
		} else {
			fmt.Printf("   Added: %s\n", dirToAdd)
			fmt.Printf("   Saved to: %s\n\n", config.GetConfigPath())
			logging.Debug("config saved successfully", "allowed_dirs", b.cfg.Tools.AllowedDirs)
		}
	} else {
		fmt.Printf("   Directory already in allowed list.\n\n")
	}

	return nil
}

// validateOllamaModel checks if the configured model is available.
// Called only when backend is "ollama".
func (b *Builder) validateOllamaModel() error {
	// Skip if not Ollama backend
	if b.cfg.API.Backend != "ollama" {
		return nil
	}

	ollamaClient, ok := b.mainClient.(*client.OllamaClient)
	if !ok {
		return nil
	}

	modelName := b.cfg.Model.Name
	ctx, cancel := context.WithTimeout(b.ctx, 10*time.Second)
	defer cancel()

	available, err := ollamaClient.IsModelAvailable(ctx, modelName)
	if err != nil {
		errStr := err.Error()
		if strings.Contains(errStr, "connection refused") || strings.Contains(errStr, "no such host") {
			if !b.options.NonInteractive {
				fmt.Fprintf(os.Stderr, "\n⚠ Ollama server is not running.\n\n")
				fmt.Fprintf(os.Stderr, "  Start it with: ollama serve\n")
				fmt.Fprintf(os.Stderr, "  Then restart gokin.\n\n")
			}
			baseURL := strings.TrimSpace(b.cfg.Model.CustomBaseURL)
			if baseURL == "" {
				baseURL = strings.TrimSpace(b.cfg.API.OllamaBaseURL)
			}
			if baseURL == "" {
				baseURL = config.DefaultOllamaBaseURL
			}
			return fmt.Errorf("ollama server not running at %s", baseURL)
		}
		logging.Debug("ollama healthcheck failed, skipping model validation", "error", err)
		return nil
	}

	if available {
		return nil
	}

	// Model not found — ask user
	return b.promptModelPull(ollamaClient, modelName)
}

// promptModelPull asks user to download a missing model.
func (b *Builder) promptModelPull(c *client.OllamaClient, modelName string) error {
	if b.options.NonInteractive {
		return fmt.Errorf("ollama model %q is not installed; install it before retrying: ollama pull %s", modelName, modelName)
	}

	fmt.Printf("\nModel '%s' is not installed.\n\n", modelName)
	fmt.Printf("Would you like to download it now? [Y/n] ")

	var response string
	fmt.Scanln(&response)
	response = strings.TrimSpace(strings.ToLower(response))

	if response != "" && response != "y" && response != "yes" {
		return fmt.Errorf("model '%s' is not available. Run: ollama pull %s", modelName, modelName)
	}

	fmt.Printf("\nDownloading %s...\n", modelName)

	err := c.PullModel(b.ctx, modelName, func(p client.PullProgress) {
		if p.Total > 0 {
			completedMB := float64(p.Completed) / (1024 * 1024)
			totalMB := float64(p.Total) / (1024 * 1024)
			if totalMB >= 1024 {
				fmt.Printf("\r  %s: %.1f%% (%.1fGB/%.1fGB)    ",
					p.Status, p.Percent, completedMB/1024, totalMB/1024)
			} else {
				fmt.Printf("\r  %s: %.1f%% (%.0fMB/%.0fMB)    ",
					p.Status, p.Percent, completedMB, totalMB)
			}
		} else {
			fmt.Printf("\r  %s...    ", p.Status)
		}
	})

	if err != nil {
		return fmt.Errorf("failed to download model: %w", err)
	}

	fmt.Printf("\n\nModel '%s' downloaded successfully!\n\n", modelName)
	return nil
}

// initClient creates the appropriate API client based on model configuration.
func (b *Builder) initClient() error {
	var err error
	// Use the factory to create the appropriate client (Gemini or Anthropic/GLM-4.7)
	b.mainClient, err = client.NewClient(b.ctx, b.cfg, b.cfg.Model.Name)
	if err != nil {
		return fmt.Errorf("failed to create client: %w", err)
	}

	// Debug: log which client was created
	if _, ok := b.mainClient.(*client.AnthropicClient); ok {
		logging.Debug("client created", "type", "Anthropic (GLM/DeepSeek)", "model", b.cfg.Model.Name)
	} else if _, ok := b.mainClient.(*client.OllamaClient); ok {
		logging.Debug("client created", "type", "Ollama", "model", b.cfg.Model.Name)
	} else {
		logging.Debug("client created", "type", "Unknown", "model", b.cfg.Model.Name)
	}

	return nil
}

// initTools creates the tool registry and executor.
func (b *Builder) initTools() error {
	if b.options.Bare {
		b.registry = tools.BareRegistry(b.workDir)
	} else {
		b.registry = tools.DefaultRegistryWithClaudeSources(b.workDir, b.options.ClaudeSettingSources, b.options.AdditionalAgentDirs...)
	}
	if err := b.registerSessionWorktreeTools(); err != nil {
		return err
	}
	b.bashSandbox = security.NewSandboxPolicy(b.workDir, bashSandboxConfig(b.cfg))
	tools.SetSandboxPolicyOnRegistry(b.registry, b.bashSandbox)
	_ = b.bashSandbox.Status(b.ctx)
	// Plugin discovery later activates LSP. Construction alone must not
	// advertise an unavailable tool or start language servers.
	b.registry.Unregister("lsp")
	if err := b.initHybridEngine(); err != nil {
		return err
	}
	// Keep bash's inner foreground deadline aligned with the configured tool
	// budget. Previously the executor allowed two minutes while Bash killed the
	// command at its hard-coded 30-second default.
	if registered, ok := b.registry.Get("bash"); ok {
		if bash, ok := registered.(*tools.BashTool); ok {
			bash.SetTimeout(b.cfg.Tools.Timeout)
		}
	}

	// Dynamic tool filtering: select tool sets based on context
	mainTools := b.selectToolSets()
	b.mainClient.SetTools(mainTools)

	b.executor = tools.NewExecutor(b.registry, b.mainClient, b.cfg.Tools.Timeout)
	if err := b.executor.BindWorkspace(tools.ExecutorWorkspace{Registry: b.registry, WorkDir: b.workDir, SandboxPolicy: b.bashSandbox}); err != nil {
		return err
	}
	b.executor.SetCostCalculator(appcontext.UsageCost)
	// Give the executor the model's context window so it can pre-emptively prune
	// old tool outputs mid-loop instead of overflowing and failing the turn.
	b.executor.SetMaxInputTokens(effectiveMaxInputTokens(b.cfg))
	b.executor.SetModelRoundTimeout(b.cfg.Tools.ModelRoundTimeout)
	b.executor.SetDeltaCheckConfig(
		b.cfg.Tools.DeltaCheck.Enabled && !b.options.Bare,
		b.cfg.Tools.DeltaCheck.Timeout,
		b.cfg.Tools.DeltaCheck.WarnOnly,
		b.cfg.Tools.DeltaCheck.MaxModules,
	)
	// Smart validation: semantic validators + context enrichment + self-review
	if b.cfg.Tools.SmartValidation.Enabled && !b.options.Bare {
		registry := tools.NewSemanticValidatorRegistry()
		registry.Register(&tools.TestQualityValidator{})
		registry.Register(&tools.CIWorkflowValidator{})
		registry.Register(&tools.VersionConsistencyValidator{})
		registry.Register(&tools.GoQualityValidator{})
		registry.Register(&tools.DockerfileValidator{})
		registry.Register(&tools.DockerComposeValidator{})
		registry.Register(&tools.SecurityValidator{})
		registry.Register(&tools.ShellValidator{})
		b.executor.SetSemanticValidators(registry)

		enricher := tools.NewContextEnricher(b.workDir)
		// Predictor wiring deferred to wireDependencies when contextPredictor is available
		b.executor.SetContextEnricher(enricher)
	}
	if threshold := b.cfg.Tools.SmartValidation.SelfReviewThreshold; threshold > 0 && !b.options.Bare {
		b.executor.SetSelfReviewThreshold(threshold)
	}
	// Per-turn hosted-model tool budget; 0 disables and the setter clamps low values.
	b.executor.SetToolBudget(b.cfg.Tools.ToolBudget)
	b.initCodeIntelligence()

	compactor := appcontext.NewResultCompactor(b.cfg.Context.ToolResultMaxChars)
	b.executor.SetCompactor(compactor)

	// Deep compressor as a second-pass safety net: ResultCompactor trims
	// the string Content; ResponseCompressor trims nested map/array Data
	// that bypasses the Content path. Shares the same char budget so the
	// two work in tandem rather than at cross-purposes.
	b.executor.SetResponseCompressor(appcontext.NewResponseCompressor(b.cfg.Context.ToolResultMaxChars))

	toolCache := tools.NewToolResultCache(tools.DefaultCacheConfig())
	b.executor.SetToolCache(toolCache)

	// Wire search cache to executor for invalidation on write operations
	if b.searchCache != nil {
		b.executor.SetSearchCache(b.searchCache)
	}

	readTracker := tools.NewFileReadTracker()
	b.executor.SetReadTracker(readTracker)
	b.readTracker = readTracker

	writeTracker := tools.NewFileWriteTracker()
	b.executor.SetWriteTracker(writeTracker)
	b.writeTracker = writeTracker

	// Enable native macOS notifications if configured
	if b.cfg.UI.NativeNotifications {
		b.executor.GetNotificationManager().EnableNativeNotifications(true)
	}

	return nil
}

// initHybridEngine resolves explicit modes before any tool declarations reach
// the model. Auto installs a lazy executor: eligible requests may advertise its
// declaration, but the secure probe and worker start only on the first execute.
// A conclusive failure makes later schemas hide the retained registry entry.
func (b *Builder) initHybridEngine() error {
	if b.registry == nil || b.options.Bare {
		return nil
	}
	mode := normalizeRuntimeEngineMode(b.cfg.Engine.Mode)
	if b.options.StartupToolCapabilityAllowed != nil || b.options.StartupToolCapabilityDenied != nil {
		replAllowed := startupCapabilityAllowsTool(
			b.options.StartupToolCapabilityAllowed, b.options.StartupToolCapabilityDenied, "repl_exec")
		harnessAllowed := startupCapabilityAllowsTool(
			b.options.StartupToolCapabilityAllowed, b.options.StartupToolCapabilityDenied, "harness")
		if !harnessAllowed {
			b.registry.Unregister("harness")
		}
		if !replAllowed {
			b.replCapabilityDisabled = true
			b.registry.Unregister("repl_exec")
			// harness is independent of Python. Preserve it only when explicitly
			// allowed and initialize its store without paying for a worker probe.
			if harnessAllowed && mode == "hybrid" {
				store, storeErr := harness.NewStore(b.workDir)
				if storeErr != nil {
					b.registry.Unregister("harness")
					return fmt.Errorf("initialize allowed continual harness: %w", storeErr)
				}
				registered, ok := b.registry.Get("harness")
				if !ok {
					return fmt.Errorf("allowed harness is not registered")
				}
				harnessTool, ok := registered.(*tools.HarnessTool)
				if !ok {
					return fmt.Errorf("harness has unexpected implementation %T", registered)
				}
				harnessTool.SetStore(store)
				b.harnessStore = store
			} else {
				b.registry.Unregister("harness")
			}
			logging.Debug("hybrid REPL startup skipped by process tool capability")
			return nil
		}
	}
	if mode == "tools" {
		b.registry.Unregister("repl_exec")
		b.registry.Unregister("harness")
		logging.Debug("hybrid engine disabled by configuration")
		return nil
	}

	detector := b.replDetector
	if detector == nil {
		detector = repl.Detect
	}
	factory := b.replFactory
	if factory == nil {
		factory = func(opts repl.Options) (hybridRuntime, error) {
			return repl.NewManager(opts)
		}
	}
	opener := b.replOpener
	if opener == nil {
		if b.replDetector == nil && b.replFactory == nil {
			opener = func(ctx context.Context, opts repl.Options) (hybridRuntime, repl.Availability) {
				return repl.OpenDetected(ctx, opts)
			}
		} else {
			opener = func(ctx context.Context, opts repl.Options) (hybridRuntime, repl.Availability) {
				availability := detector(ctx, opts.WorkDir)
				if !availability.Available {
					return nil, availability
				}
				opts.PythonPath = availability.PythonPath
				opts.Backend = availability.Backend
				manager, err := factory(opts)
				if err != nil {
					return nil, repl.Availability{Reason: fmt.Sprintf("initialize hybrid runtime: %v", err)}
				}
				return manager, availability
			}
		}
	}
	baseOptions := repl.Options{
		WorkDir:          b.workDir,
		CellTimeout:      b.cfg.Engine.REPL.CellTimeout,
		MaxCodeBytes:     b.cfg.Engine.REPL.MaxCodeBytes,
		MaxResponseBytes: b.cfg.Engine.REPL.MaxResponseBytes,
		MaxMemoryBytes:   b.cfg.Engine.REPL.MaxMemoryBytes,
	}
	if mode == "auto" {
		registered, ok := b.registry.Get("repl_exec")
		if !ok {
			return fmt.Errorf("auto hybrid repl_exec is not registered")
		}
		replTool, ok := registered.(*tools.ReplExecTool)
		if !ok {
			return fmt.Errorf("repl_exec has unexpected implementation %T", registered)
		}
		preflight := b.replPreflight
		if preflight == nil && b.replDetector == nil && b.replFactory == nil && b.replOpener == nil {
			preflight = repl.Preflight
		}
		if preflight != nil {
			availability := preflight(b.workDir)
			if !availability.Available {
				// Retain the known capability in the registry so an explicit
				// --tools repl_exec is not misdiagnosed as a typo. The failed lazy
				// state keeps it out of every schema and guarantees no later probe.
				b.deferredHybrid = &deferredHybridInit{
					registry:  b.registry,
					opener:    opener,
					opts:      baseOptions,
					attempted: true,
					err:       availability.Error(),
				}
				replTool.SetManager(b.deferredHybrid)
				logging.Debug("hybrid auto mode disabled by process-free preflight",
					"reason", availability.Reason)
				return nil
			}
		}
		// Keep one stable lazy executor behind the declaration. Classification may
		// offer repl_exec, but no sandbox/Python process starts unless the model
		// actually invokes execute.
		b.deferredHybrid = &deferredHybridInit{
			registry: b.registry,
			opener:   opener,
			opts:     baseOptions,
		}
		replTool.SetManager(b.deferredHybrid)
		logging.Debug("hybrid auto mode worker deferred until first repl_exec execution")
		return nil
	}

	components, err := initializeHybridComponents(
		b.ctx, b.registry, opener, baseOptions, true)
	if err != nil {
		b.registry.Unregister("repl_exec")
		b.registry.Unregister("harness")
		return fmt.Errorf("engine.mode=hybrid requires a secure REPL runtime: %w", err)
	}
	components.publish()
	b.replManager = components.manager
	b.harnessStore = components.store
	logging.Info("hybrid engine enabled",
		"mode", mode, "backend", components.availability.Backend,
		"python", components.availability.PythonPath)
	return nil
}

// initCodeIntelligence activates the existing managed-gopls subsystem when
// gopls is installed. Construction is cheap and does not start a process;
// startup remains lazy until the first semantic query or Go mutation.
func (b *Builder) initCodeIntelligence() {
	if b.options.Bare || b.registry == nil || b.executor == nil {
		return
	}
	if _, err := exec.LookPath("gopls"); err != nil {
		logging.Debug("managed Go intelligence unavailable", "error", err)
		return
	}
	provider, err := codeintel.NewGoplsProvider(b.workDir, codeintel.Options{})
	if err != nil {
		logging.Warn("managed Go intelligence disabled", "error", err)
		return
	}
	b.wireCodeIntelligence(provider)
}

func (b *Builder) wireCodeIntelligence(provider codeintel.ReadOnlyProvider) {
	if provider == nil || b.registry == nil || b.executor == nil {
		return
	}
	adapter := &codeIntelligenceAdapter{provider: provider}
	for _, name := range []string{"go_to_definition", "find_references", "go_search"} {
		tool, ok := b.registry.Get(name)
		if !ok {
			continue
		}
		if aware, ok := tool.(tools.SemanticProviderAware); ok {
			aware.SetSemanticProvider(adapter)
		}
	}
	b.executor.SetGoDiagnosticsProvider(adapter)
	b.codeIntelProvider = provider
	logging.Debug("managed Go intelligence wired", "workspace", b.workDir)
}

// effectiveMaxInputTokens resolves the context window used by runtime guards.
// An explicit context.max_input_tokens override wins over model metadata; this
// matters for compatible proxies that expose GLM-5.2 with a smaller window.
func effectiveMaxInputTokens(cfg *config.Config) int {
	if cfg == nil {
		return 0
	}
	if window := cfg.Context.InputWindow(cfg.ModelProvider(), cfg.Model.Name); window > 0 {
		return window
	}
	return appcontext.GetProviderModelLimits(cfg.ModelProvider(), cfg.Model.Name).MaxInputTokens
}

// selectToolSets determines which tool sets to include based on the current context.
func (b *Builder) selectToolSets() []*genai.Tool {
	if b.options.Bare {
		return b.registry.GeminiTools()
	}
	// For Ollama models, use a reduced tool set
	if b.cfg.API.Backend == "ollama" {
		sets := []tools.ToolSet{tools.ToolSetOllamaCore}
		if strings.EqualFold(strings.TrimSpace(b.cfg.Engine.Mode), "hybrid") {
			sets = append(sets, tools.ToolSetHybrid, tools.ToolSetHarness)
		}

		// Add git tools if we're in a git repository
		if b.isInGitRepo() {
			sets = append(sets, tools.ToolSetGit)
		}

		schema := b.registry.FilteredGeminiTools(sets...)
		logging.Debug("ollama tool filtering",
			"sets", fmt.Sprintf("%v", sets),
			"total_tools", toolSchemaDeclarationCount(schema))
		return schema
	}

	// For cloud models: base tool sets
	// Router will override per-request via SetTools in Execute()
	sets := []tools.ToolSet{
		tools.ToolSetCore,
		tools.ToolSetFileOps,
		tools.ToolSetWeb,
	}

	// Add git tools if we're in a git repository
	if b.isInGitRepo() {
		sets = append(sets, tools.ToolSetGit)
	}

	// Include remaining sets as fallback for non-routed code paths
	sets = append(sets, tools.ToolSetPlanning, tools.ToolSetAgent,
		tools.ToolSetAdvanced, tools.ToolSetMemory)
	if strings.EqualFold(strings.TrimSpace(b.cfg.Engine.Mode), "hybrid") {
		sets = append(sets, tools.ToolSetHybrid, tools.ToolSetHarness)
	}

	schema := b.registry.FilteredGeminiTools(sets...)
	logging.Debug("tool filtering",
		"sets", fmt.Sprintf("%v", sets),
		"total_tools", toolSchemaDeclarationCount(schema))
	return schema
}

func toolSchemaDeclarationCount(schema []*genai.Tool) int {
	total := 0
	for _, envelope := range schema {
		if envelope != nil {
			total += len(envelope.FunctionDeclarations)
		}
	}
	return total
}

// isInGitRepo checks if the working directory is inside a git repository.
func (b *Builder) isInGitRepo() bool {
	return b.gitProbes.IsGitRepo(b.workDir)
}

// initSession creates the chat session and context management.
func (b *Builder) initSession() error {
	b.session = chat.NewSession()
	b.session.SetToolSchemaProfile(toolschema.New(b.cfg.Tools.DeferredSchemas))
	b.session.SetWorkDir(b.workDir)
	// The foreground SkillTool and persisted Session must share one stable
	// invocation ledger. initTools runs before initSession, so bind it here and
	// keep the pointer stable across resume (RestoreFromState mutates the ledger
	// contents rather than replacing the object).
	if b.registry != nil {
		if registered, ok := b.registry.Get("ssh"); ok {
			if sshTool, ok := registered.(*tools.SSHTool); ok {
				sshTool.SetWorkspaceSource(b.session.SSHWorkspace)
			}
		}
		if registered, ok := b.registry.Get("skill"); ok {
			if skillTool, ok := registered.(*tools.SkillTool); ok {
				skillTool.SetInvocationLedger(b.session.InvocationLedger())
			}
		}
	}
	// Tag the session with the active provider so the auto-resume path
	// can refuse cross-provider loads. See Session.Provider docstring
	// for the history-incompatibility problem this guards against.
	b.session.SetProvider(runtimeProviderForConfig(b.cfg))

	if b.options.Bare {
		b.projectInfo = &appcontext.ProjectInfo{}
	} else {
		b.projectInfo = appcontext.DetectProject(b.workDir)
	}

	b.promptBuilder = appcontext.NewPromptBuilder(b.workDir, b.projectInfo)
	b.promptBuilder.SetBareMode(b.options.Bare)
	if b.options.Bare {
		b.promptBuilder.SetPlanAutoDetect(false)
	} else {
		b.projectMemory = appcontext.NewProjectMemoryWithClaudeSources(b.workDir, b.options.ClaudeSettingSources)
		if err := b.projectMemory.Load(); err != nil {
			logging.Debug("project memory not loaded", "error", err)
		}
		// Start watching for instruction file changes (GOKIN.md, CLAUDE.md, etc.)
		if err := b.projectMemory.StartWatching(b.ctx, 500); err != nil {
			logging.Debug("project memory file watching not started", "error", err)
		}
	}
	b.promptBuilder.SetProjectMemory(b.projectMemory)
	b.promptBuilder.SetGlobalMemoryEnabled(b.cfg.Memory.AllowGlobal)
	if b.memStore != nil && b.cfg.Memory.AutoInject {
		b.promptBuilder.SetMemoryStore(b.memStore)
	}
	if b.projectLearning != nil {
		b.promptBuilder.SetProjectLearning(b.projectLearning)
	}
	if b.projectMemory != nil {
		b.projectMemory.OnReload(func() {
			b.promptBuilder.Invalidate()
		})
	}
	if !b.options.Bare {
		b.promptBuilder.SetPlanAutoDetect(b.cfg.Plan.AutoDetect)
	}

	// Initialize session memory for automatic context extraction
	if !b.options.Bare {
		smConfig := appcontext.SessionMemoryConfig{
			Enabled:                 b.cfg.SessionMemory.Enabled,
			MinTokensToInit:         b.cfg.SessionMemory.MinTokensToInit,
			MinTokensBetweenUpdates: b.cfg.SessionMemory.MinTokensBetweenUpdates,
			ToolCallsBetweenUpdates: b.cfg.SessionMemory.ToolCallsBetweenUpdates,
		}
		// Fill sane thresholds when enabled-but-unconfigured (thresholds 0), WITHOUT
		// flipping Enabled — the old `MinTokensToInit==0 → full default` overrode an
		// explicit `enabled:false`, so a user who turned session memory off in the
		// YAML still got it. Respect the enable flag; only repair zero thresholds.
		if smConfig.Enabled && smConfig.MinTokensToInit == 0 {
			d := appcontext.DefaultSessionMemoryConfig()
			smConfig.MinTokensToInit = d.MinTokensToInit
			smConfig.MinTokensBetweenUpdates = d.MinTokensBetweenUpdates
			smConfig.ToolCallsBetweenUpdates = d.ToolCallsBetweenUpdates
		}
		b.sessionMemory = appcontext.NewSessionMemoryManager(b.workDir, smConfig)
		b.sessionMemory.SetModelRoundTimeout(b.cfg.Tools.ModelRoundTimeout)
		b.sessionMemory.RestoreForSession(b.session.GetID(), "")
		b.sessionMemory.SetSummarizer(appcontext.NewClientSessionSummarizer(b.mainClient))
		if b.projectLearning != nil {
			b.sessionMemory.SetProjectLearning(b.projectLearning)
		}
		b.promptBuilder.SetSessionMemory(b.sessionMemory)

		b.workingMemory = appcontext.NewWorkingMemoryManager(b.workDir)
		b.promptBuilder.SetWorkingMemory(b.workingMemory)
	}

	// Provider-specific prompt addendum (DeepSeek operating rules, etc.)
	// + prefix-caching capability (gates the question-only prompt trimming).
	provider := runtimeProviderForConfig(b.cfg)
	b.promptBuilder.SetProvider(provider)
	b.promptBuilder.SetPrefixCachingEnabled(appcontext.ProviderSupportsPrefixCaching(provider))

	// Ensure .gokin working files are in .gitignore
	if !b.options.Bare {
		appcontext.EnsureGokinGitignore(b.workDir)
	}

	// Detect git worktree for session isolation awareness
	if !b.options.Bare {
		if wt := b.gitProbes.DetectWorktree(b.workDir); wt != nil && !wt.IsMainWorktree {
			logging.Info("running inside git worktree",
				"branch", wt.Branch,
				"head", wt.Head,
				"main_root", b.gitProbes.GetMainWorktreeRoot(b.workDir))
		}
	}

	b.contextManager = appcontext.NewContextManager(b.ctx, b.session, b.mainClient, &b.cfg.Context)
	if b.options.NonInteractive {
		// Session restore can trigger count callbacks before RunHeadless installs
		// its invocation. Defer automatic model work to its bounded request path.
		b.contextManager.SetAuxiliaryRequestContext(client.ContextWithBoundedAuxiliaryRequests(b.ctx))
	}
	b.contextManager.SetModelRoundTimeout(b.cfg.Tools.ModelRoundTimeout)
	b.contextAgent = appcontext.NewContextAgent(b.contextManager, b.session, b.configDir)

	// Initialize context predictor for predictive file loading
	if !b.options.Bare {
		b.contextPredictor = appcontext.NewContextPredictor(b.workDir)
		logging.Debug("context predictor initialized")
	}

	// Start session watcher for auto-updating token counts
	b.contextManager.StartSessionWatcher()

	// Create session manager for auto-save/load
	if b.cfg.Session.Enabled {
		smConfig := chat.SessionManagerConfig{
			Enabled:      b.cfg.Session.Enabled,
			SaveInterval: b.cfg.Session.SaveInterval,
			AutoLoad:     b.cfg.Session.AutoLoad,
		}
		var err error
		b.sessionManager, err = chat.NewSessionManager(b.session, smConfig)
		if err != nil {
			logging.Warn("session persistence disabled", "error", err)
			b.sessionManager = nil
		}
	}

	return nil
}

// initBareManagers wires only the infrastructure required by Read, Edit, and
// Bash. A lightweight runner is retained as an internal compatibility object
// because shared shutdown/UI wiring expects one, but no model-visible task or
// coordination tool can reach it and no agent stores are loaded.
func (b *Builder) initBareManagers() error {
	if b.cfg.Permission.Enabled {
		rules := permission.NewRulesFromConfig(b.cfg.Permission.DefaultPolicy, b.cfg.Permission.Rules)
		b.permManager = permission.NewManager(rules, true)
	} else {
		b.permManager = permission.NewManager(nil, false)
	}
	b.permManager.SetDontAsk(b.cfg.Permission.DontAsk)
	b.executor.SetPermissions(b.permManager)

	sandboxOff := !b.cfg.Tools.Bash.Sandbox
	permissionOff := !b.cfg.Permission.Enabled
	b.executor.SetUnrestrictedMode(sandboxOff && permissionOff)

	b.planManager = plan.NewManager(b.cfg.Plan.Enabled, b.cfg.Plan.RequireApproval)
	b.planManager.SetWorkDir(b.workDir)
	b.planManager.EnableUndo(10)
	if b.promptBuilder != nil {
		b.promptBuilder.SetPlanManager(b.planManager)
	}
	if b.contextManager != nil {
		b.contextManager.SetPlanManager(b.planManager)
	}

	b.hooksManager = hooks.NewManager(false, b.workDir)
	b.hooksManager.ConfigureClaudeFlagHooks(b.options.ClaudeFlagHooks)
	b.executor.SetHooks(b.hooksManager)
	b.taskManager = tasks.NewManager(b.workDir)
	b.undoManager = undo.NewManager()

	b.agentRunner = agent.NewRunner(b.ctx, b.mainClient, b.registry, b.workDir)
	b.agentRunner.SetPermissions(b.permManager)
	b.agentRunner.SetHooks(b.hooksManager)
	b.agentRunner.SetThinkingMode(b.cfg.Model.ThinkingMode)
	b.agentRunner.SetContextConfig(&b.cfg.Context)
	b.agentRunner.SetDeferredSchemas(b.cfg.Tools.DeferredSchemas)
	b.agentRunner.SetModelRoundTimeout(b.cfg.Tools.ModelRoundTimeout)
	b.agentRunner.SetWorkspaceIsolationEnabled(false)
	b.agentRunner.SetDoneGateConfig(b.cfg.DoneGate)

	// Built-ins remain available to an interactive human, but aliases and
	// project/global command files are not inspected.
	b.commandHandler = commands.NewHandler()
	b.commandHandler.SealBootPhase()

	if readTool, ok := b.registry.Get("read"); ok {
		if rt, ok := readTool.(*tools.ReadTool); ok {
			rt.SetWorkDir(b.workDir)
		}
	}
	if editTool, ok := b.registry.Get("edit"); ok {
		if et, ok := editTool.(*tools.EditTool); ok {
			et.SetWorkDir(b.workDir)
			et.SetReadTracker(b.readTracker)
			et.SetRequireReadBeforeEdit(b.cfg.Tools.RequireReadBeforeEdit)
			et.SetUndoManager(b.undoManager)
		}
	}
	if len(b.cfg.Tools.AllowedDirs) > 0 {
		tools.SetAllowedDirsOnRegistry(b.registry, b.cfg.Tools.AllowedDirs)
	}
	return nil
}

// initManagers creates various manager components.
func (b *Builder) initManagers() error {
	if b.options.Bare {
		if !b.options.ClaudeSessionAgents.Empty() {
			return fmt.Errorf("--agents is unavailable in minimal bare mode")
		}
		if len(b.options.PluginDirs) > 0 {
			return fmt.Errorf("--plugin-dir is unavailable in minimal bare mode")
		}
		return b.initBareManagers()
	}
	// Permission manager
	if b.cfg.Permission.Enabled {
		rules := permission.NewRulesFromConfig(b.cfg.Permission.DefaultPolicy, b.cfg.Permission.Rules)
		b.permManager = permission.NewManager(rules, true)
	} else {
		b.permManager = permission.NewManager(nil, false)
	}
	b.permManager.SetDontAsk(b.cfg.Permission.DontAsk)
	b.executor.SetPermissions(b.permManager)

	// Set unrestricted mode when both sandbox and permissions are off
	// In this mode, preflight check errors become warnings (no blocking)
	sandboxOff := !b.cfg.Tools.Bash.Sandbox
	permissionOff := !b.cfg.Permission.Enabled
	b.executor.SetUnrestrictedMode(sandboxOff && permissionOff)
	if sandboxOff && permissionOff {
		logging.Debug("unrestricted mode enabled: sandbox=off, permission=off")
	}

	// Plan manager
	b.planManager = plan.NewManager(b.cfg.Plan.Enabled, b.cfg.Plan.RequireApproval)
	b.planManager.SetWorkDir(b.workDir)
	b.planManager.EnableUndo(10)
	if b.promptBuilder != nil {
		b.promptBuilder.SetPlanManager(b.planManager)
	}
	if b.contextManager != nil {
		b.contextManager.SetPlanManager(b.planManager)
	}

	// Adaptive replan handler: uses LLM to generate replacement steps on fatal errors
	b.planManager.SetReplanHandler(func(ctx context.Context, p *plan.Plan, failedStep *plan.Step) ([]*plan.Step, error) {
		prompt := fmt.Sprintf(
			"A plan step failed with a fatal error.\n"+
				"Plan: %s\nFailed step %d: %s\nError: %s\n\n"+
				"Generate 1-3 replacement steps to work around this failure and achieve the original goal.\n"+
				"Return each step as a line: STEP: <title> | <description>\n"+
				"Be concise.",
			p.Title, failedStep.ID, failedStep.Title, failedStep.Error)

		onText := func(_ string) {} // discard streaming text
		_, result, err := b.agentRunner.SpawnWithContext(ctx, "plan", prompt, 10, "", "", onText, false, nil)
		if err != nil {
			return nil, err
		}
		if result == nil || result.Output == "" {
			return nil, fmt.Errorf("empty replan response")
		}

		// Parse "STEP: title | description" lines
		var steps []*plan.Step
		for line := range strings.SplitSeq(result.Output, "\n") {
			line = strings.TrimSpace(line)
			if !strings.HasPrefix(line, "STEP:") {
				continue
			}
			line = strings.TrimPrefix(line, "STEP:")
			line = strings.TrimSpace(line)
			parts := strings.SplitN(line, "|", 2)
			title := strings.TrimSpace(parts[0])
			desc := ""
			if len(parts) > 1 {
				desc = strings.TrimSpace(parts[1])
			}
			if title != "" {
				steps = append(steps, &plan.Step{Title: title, Description: desc})
			}
		}
		if len(steps) == 0 {
			return nil, fmt.Errorf("no steps parsed from replan response")
		}
		return steps, nil
	})

	// Plan persistence store
	if b.configDirErr == nil {
		planStore, err := plan.NewPlanStore(b.configDir)
		if err != nil {
			logging.Warn("plan persistence disabled", "error", err)
		} else {
			b.planManager.SetPlanStore(planStore)
			logging.Debug("plan store initialized", "dir", b.configDir)

			// Auto-load most recent resumable plan (but don't execute)
			if loadedPlan, err := b.planManager.LoadPausedPlan(); err == nil && loadedPlan != nil {
				logging.Debug("loaded resumable plan from previous session",
					"id", loadedPlan.ID,
					"title", loadedPlan.Title,
					"status", loadedPlan.Status,
					"pending_steps", loadedPlan.PendingCount(),
				)
			}
		}

		// Loops manager — autonomous recurring tasks (v0.81+).
		// State files live in <configDir>/loops/*.json. Initialization
		// loads any existing loops automatically; auto-resume happens
		// when App.Run starts the background scheduler.
		loopStorage := loops.NewFileStorage(filepath.Join(b.configDir, "loops"))
		b.loopManager = loops.NewManager(loopStorage)
		// Loops persist globally; stamp the creating workspace so another
		// project's gokin never schedules them.
		b.loopManager.SetWorkDir(b.workDir)
		logging.Debug("loops manager initialized", "dir", filepath.Join(b.configDir, "loops"))

		// Per-loop human-readable markdown lives in the project's
		// .gokin/loops/ directory (separate from the global config dir
		// — these are project-scoped artifacts the user can grep / git
		// add / git ignore as desired).
		if b.workDir != "" {
			b.loopMemory = loops.NewMemoryWriter(b.workDir)
			logging.Debug("loops memory writer initialized", "dir", filepath.Join(b.workDir, ".gokin", "loops"))
		}
	}

	// Hooks manager: hooks from the main config first, then project-level
	// <workDir>/.gokin/hooks.yaml (same schema; runs after config hooks).
	workspaceTrusted := hooks.IsWorkspaceTrusted(b.workDir, b.cfg.Hooks.TrustedWorkspaces)
	if b.registry != nil {
		if registered, ok := b.registry.Get("skill"); ok {
			if skillTool, ok := registered.(*tools.SkillTool); ok {
				// Repository-owned skill allowed-tools grants are executable
				// configuration. Reuse the exact, user-owned workspace trust
				// boundary already required for more-powerful project hooks.
				skillTool.SetWorkspaceTrusted(workspaceTrusted)
				skillTool.SetShellExecutionDisabled(b.cfg.Tools.DisableSkillShellExecution)
			}
		}
	}
	b.hooksManager = hooks.NewManager(b.cfg.Hooks.Enabled, b.workDir)
	userSettingsDir, settingsDirErr := hooks.ClaudeUserSettingsDir()
	if settingsDirErr != nil && (b.cfg.Hooks.Enabled || len(b.options.PluginDirs) > 0) {
		return fmt.Errorf("resolve Claude settings directory: %w", settingsDirErr)
	}
	b.hooksManager.ConfigureClaudeManagedSettings(hooks.ClaudeManagedSettingsDir())
	b.hooksManager.ConfigureClaudeSettingSources(b.options.ClaudeSettingSources)
	b.hooksManager.ConfigureClaudeFlagHooks(b.options.ClaudeFlagHooks)
	if b.options.NoPlugins {
		if len(b.options.PluginDirs) > 0 {
			return fmt.Errorf("--plugin-dir cannot be combined with --no-plugins")
		}
		b.hooksManager.DisableClaudePlugins()
	} else {
		b.hooksManager.ConfigureClaudePlugins(b.options.PluginDirs)
	}
	b.hooksManager.ConfigureClaudeSettings(b.workDir, userSettingsDir, workspaceTrusted)
	b.options.Lifecycle.Phase("plugin_cache_sync")
	b.syncStartupPlugins(userSettingsDir, workspaceTrusted)
	b.options.Lifecycle.Phase("managers_init")
	if err := b.hooksManager.RefreshClaudeSettings(); err != nil {
		if len(b.options.PluginDirs) > 0 {
			return fmt.Errorf("load plugins: %w", err)
		}
		logging.Warn("Claude settings hooks unavailable", "error", err)
	}
	for _, issue := range b.hooksManager.ClaudeDependencyWarnings() {
		logging.Warn("plugin dependencies", "issue", issue)
		if !strings.Contains(b.pluginStartupSummary, issue) {
			b.pluginStartupSummary += "\n" + issue
		}
	}
	if b.registry != nil {
		if registered, ok := b.registry.Get("skill"); ok {
			if skill, ok := registered.(*tools.SkillTool); ok {
				skill.ConfigureClaudePlugins(b.hooksManager)
			}
		}
	}
	for _, hookCfg := range b.cfg.Hooks.Hooks {
		b.hooksManager.AddHook(&hooks.Hook{
			Name:        hookCfg.Name,
			Type:        hooks.Type(hookCfg.Type),
			ToolName:    hookCfg.ToolName,
			Command:     hookCfg.Command,
			Enabled:     hookCfg.Enabled,
			Condition:   hooks.Condition(hookCfg.Condition),
			FailOnError: hookCfg.FailOnError,
			DependsOn:   hookCfg.DependsOn,
			Source:      "config",
		})
	}
	projectHooksPath := filepath.Join(b.workDir, ".gokin", "hooks.yaml")
	if workspaceTrusted {
		if projectHooks, err := hooks.LoadFile(projectHooksPath); err != nil {
			// Boot must survive a typo'd trusted project file, but the user has to
			// see the problem — same warn-and-continue convention as aliases.
			logging.Warn("project hooks not loaded", "error", err)
		} else {
			for _, h := range projectHooks {
				h.Source = "project"
				b.hooksManager.AddHook(h)
			}
		}
	} else if _, err := os.Stat(projectHooksPath); err == nil {
		logging.Warn("project hooks ignored for untrusted workspace",
			"workspace", b.workDir,
			"config_key", "hooks.trusted_workspaces")
	}
	b.executor.SetHooks(b.hooksManager)

	// Auto-formatter
	formatters := tools.DefaultFormatters()
	maps.Copy(formatters, b.cfg.Tools.Formatters)
	b.executor.SetFormatter(tools.NewFormatter(formatters, 5*time.Second))

	// Task manager
	b.taskManager = tasks.NewManager(b.workDir)

	// Undo manager
	b.undoManager = undo.NewManager()

	// Agent runner
	b.agentRunner = agent.NewRunner(b.ctx, b.mainClient, b.registry, b.workDir)
	b.agentRunner.SetPermissions(b.permManager)
	b.agentRunner.SetHooks(b.hooksManager)
	b.agentRunner.SetThinkingMode(b.cfg.Model.ThinkingMode) // adaptive thinking for sub-agents
	b.agentRunner.SetContextConfig(&b.cfg.Context)
	b.agentRunner.SetDeferredSchemas(b.cfg.Tools.DeferredSchemas)
	b.agentRunner.SetModelRoundTimeout(b.cfg.Tools.ModelRoundTimeout)
	b.agentRunner.SetWorkspaceIsolationEnabled(b.cfg.Plan.WorkspaceIsolation)
	if b.cfg.Plan.WorkspaceIsolation {
		settingsDir := b.options.ClaudeWorktreeSettingsDir
		if settingsDir == "" {
			settingsDir = b.workDir
		}
		base, err := hooks.ReadClaudeWorktreeBaseRef(settingsDir, userSettingsDir, hooks.ClaudeManagedSettingsDir(), b.options.ClaudeSettingSources, b.options.ClaudeWorktreeBaseRef)
		if err != nil {
			return fmt.Errorf("resolve subagent worktree base: %w", err)
		}
		b.agentRunner.SetWorkspaceBaseRef(base)
	}
	b.agentRunner.SetDoneGateConfig(b.cfg.DoneGate)
	if b.readTracker != nil {
		tracker := b.readTracker
		b.agentRunner.SetRecentFilesProvider(func(limit int) []string {
			return tracker.RecentlyReadFiles(limit)
		})
	}
	if b.writeTracker != nil {
		tracker := b.writeTracker
		b.agentRunner.SetModifiedFilesProvider(func(limit int) []string {
			return tracker.RecentlyModifiedFiles(limit)
		})
	}

	// Wire agent store for checkpoint persistence
	if b.configDirErr == nil {
		agentStore, err := agent.NewAgentStore(b.configDir)
		if err != nil {
			logging.Warn("failed to create agent store", "error", err)
		} else {
			b.agentRunner.SetStore(agentStore)
		}
	}

	// Command handler — overlays user aliases from ~/.config/gokin/aliases.yaml
	// on top of the built-in shortcuts. Missing file is silently ignored so
	// first-time users don't see a scary startup error.
	b.commandHandler = commands.NewHandler()
	if b.configDir != "" {
		aliasPath := filepath.Join(b.configDir, "aliases.yaml")
		if err := b.commandHandler.LoadAliasesFromFile(aliasPath); err != nil {
			logging.Warn("failed to load command aliases", "path", aliasPath, "error", err)
		}
	}

	// File-based slash commands: <workDir>/.gokin/commands/*.md (project,
	// wins conflicts) + <configDir>/commands/*.md (global). Builtins always
	// win; broken files warn instead of failing boot.
	globalCmdDir := ""
	if b.configDir != "" {
		globalCmdDir = filepath.Join(b.configDir, "commands")
	}
	fileCommands, fileCmdWarnings := b.commandHandler.LoadFileCommands(
		filepath.Join(b.workDir, ".gokin", "commands"), globalCmdDir)
	for _, w := range fileCmdWarnings {
		logging.Warn("file command", "warning", w)
	}
	b.fileCommands = fileCommands
	if b.registry != nil {
		if registered, ok := b.registry.Get("skill"); ok {
			if skill, ok := registered.(*tools.SkillTool); ok {
				b.commandHandler.ConfigureSkillResolver(skill.HasUserSkill)
			}
		}
	}

	// Seal the boot phase — the handler is now immutable and will be shared
	// across goroutines. Any later LoadFileCommands/LoadAliasesFromFile call
	// will panic (catches accidental post-boot mutation).
	b.commandHandler.SealBootPhase()

	// Infer model capability once — BOTH the live task router and the smart
	// router need it. Without it on the live Router, the weak-model thinking
	// multiplier and capability-tier adaptations silently never fire (the
	// nil-guard in router.selectThinkingBudget / decompose / self-review skips
	// them), so weak models get LESS thinking than intended, not more.
	b.modelCapability = router.InferModelCapability(runtimeProviderForConfig(b.cfg), b.cfg.Model.Name)

	// Initialize task router
	routerCfg := &router.RouterConfig{
		Enabled:            true,
		DecomposeThreshold: 4,
		ParallelThreshold:  7,
		ModelCapability:    b.modelCapability,
		EngineMode:         b.cfg.Engine.Mode,
	}
	b.taskRouter = router.NewRouter(routerCfg, b.executor, b.agentRunner, b.mainClient, b.registry, b.isInGitRepo(), b.workDir)
	b.taskRouter.SetThinkingMode(b.cfg.Model.ThinkingMode) // adaptive per-request thinking
	b.taskRouter.SetPlanMode(b.cfg.Plan.Enabled)           // keep per-request tool filtering plan-mode aware

	// Wire plan manager to router for plan-aware routing
	// When a plan is active, router avoids nested decomposition
	if b.planManager != nil {
		b.taskRouter.SetPlanChecker(b.planManager)
	}

	logging.Debug("task router initialized",
		"enabled", routerCfg.Enabled,
		"decompose_threshold", routerCfg.DecomposeThreshold,
		"parallel_threshold", routerCfg.ParallelThreshold)

	// Initialize Task Orchestrator (Unified)
	b.taskOrchestrator = NewTaskOrchestrator(5, 10*time.Minute)
	b.taskOrchestrator.SetOnStatusChange(func(id string, status OrchestratorTaskStatus) {
		// UI updates will be handled via App's program
	})
	logging.Debug("task orchestrator initialized", "max_concurrent", 5)

	// === PHASE 5: Agent System Improvements (6→10) ===

	// 1. Agent Type Registry (dynamic agent types) + file-based custom
	// agents: <workDir>/.gokin/agents/*.md (project, wins conflicts) and
	// <configDir>/agents/*.md (global). Builtin types always win; broken
	// files warn instead of failing boot — same pattern as file commands.
	b.agentTypeRegistry = agent.NewAgentTypeRegistry()
	globalAgentsDir := ""
	if b.configDirErr == nil && b.configDir != "" {
		globalAgentsDir = filepath.Join(b.configDir, "agents")
	}
	fileAgentTypes, agentTypeWarnings := agent.LoadAgentTypeFiles(
		b.agentTypeRegistry, filepath.Join(b.workDir, ".gokin", "agents"), globalAgentsDir)
	for _, w := range agentTypeWarnings {
		logging.Warn("file agent type", "warning", w)
	}
	if len(fileAgentTypes) > 0 {
		logging.Info("file agent types loaded", "count", len(fileAgentTypes))
	}
	if !b.cfg.Bare && !b.options.Bare {
		workspace, userDir, additional := b.workDir, userSettingsDir, b.options.AdditionalAgentDirs
		if !b.options.ClaudeSettingSources.Includes(claudesources.Project) {
			workspace, additional = "", nil
		}
		if !b.options.ClaudeSettingSources.Includes(claudesources.User) {
			userDir = ""
		}
		b.agentTypeRegistry.ConfigureClaudeAgentFiles(workspace, userDir, hooks.ClaudeManagedSettingsDir(), additional)
		if !b.options.ClaudeSessionAgents.Empty() {
			if err := agent.CheckClaudeAgentSideloads(hooks.ClaudeManagedSettingsDir()); err != nil {
				return err
			}
			b.agentTypeRegistry.SetClaudeSessionAgents(b.options.ClaudeSessionAgents, false)
		}
		b.agentTypeRegistry.ConfigureClaudePlugins(b.hooksManager)
		for _, warning := range b.agentTypeRegistry.PluginWarnings() {
			logging.Warn("plugin agent type", "warning", warning)
		}
	}
	b.agentRunner.SetTypeRegistry(b.agentTypeRegistry)
	logging.Debug("agent type registry initialized")

	// 2. Strategy Optimizer (learns from outcomes)
	if b.configDirErr == nil {
		b.strategyOptimizer = agent.NewStrategyOptimizer(b.configDir)
		b.agentRunner.SetStrategyOptimizer(b.strategyOptimizer)
		logging.Debug("strategy optimizer initialized")

		// 2b. Delegation Metrics (adaptive delegation rules)
		b.delegationMetrics = agent.NewDelegationMetrics(b.configDir)
		b.agentRunner.SetDelegationMetrics(b.delegationMetrics)
		logging.Debug("delegation metrics initialized")
	}

	// 3. Coordinator for task orchestration
	coordConfig := &agent.CoordinatorConfig{MaxParallel: 3}
	b.coordinator = agent.NewCoordinator(b.ctx, b.agentRunner, coordConfig)
	b.coordinator.Start()
	logging.Debug("coordinator initialized", "max_parallel", 3)

	// 4. Meta-Agent (monitors and optimizes agents)
	metaConfig := agent.DefaultMetaAgentConfig()
	metaConfig.StuckThreshold = config.ModelWatchdogTimeout(b.cfg.Tools.ModelRoundTimeout)
	b.metaAgent = agent.NewMetaAgent(
		b.ctx,
		b.agentRunner,
		b.coordinator,
		b.strategyOptimizer,
		b.agentTypeRegistry,
		metaConfig,
	)
	b.metaAgent.Start()
	b.agentRunner.SetMetaAgent(b.metaAgent)
	logging.Debug("meta-agent initialized",
		"check_interval", metaConfig.CheckInterval,
		"stuck_threshold", metaConfig.StuckThreshold)

	// === PHASE 6: Tree Planner ===
	// 5. Tree Planner for planned execution mode
	treePlannerConfig := agent.DefaultTreePlannerConfig()
	if b.cfg.Plan.PlanningTimeout > 0 {
		treePlannerConfig.PlanningTimeout = b.cfg.Plan.PlanningTimeout
	} else if b.cfg.Tools.ModelRoundTimeout > 0 {
		treePlannerConfig.PlanningTimeout = b.cfg.Tools.ModelRoundTimeout
	}
	treePlannerConfig.UseLLMExpansion = b.cfg.Plan.UseLLMExpansion

	// Apply algorithm from config
	if b.cfg.Plan.Algorithm != "" {
		algo := agent.SearchAlgorithm(b.cfg.Plan.Algorithm)
		switch algo {
		case agent.SearchAlgorithmBeam, agent.SearchAlgorithmMCTS, agent.SearchAlgorithmAStar:
			treePlannerConfig.Algorithm = algo
		default:
			logging.Warn("unknown tree search algorithm, using beam",
				"algorithm", b.cfg.Plan.Algorithm)
		}
	}

	b.treePlanner = agent.NewTreePlanner(
		treePlannerConfig,
		b.strategyOptimizer,
		nil, // Reflector will be set per-agent
		b.mainClient,
	)
	b.agentRunner.SetTreePlanner(b.treePlanner)
	b.agentRunner.SetPlanningModeEnabled(b.cfg.Plan.Enabled)
	b.agentRunner.SetRequireApprovalEnabled(b.cfg.Plan.RequireApproval)
	logging.Debug("tree planner initialized",
		"algorithm", treePlannerConfig.Algorithm,
		"beam_width", treePlannerConfig.BeamWidth,
		"max_depth", treePlannerConfig.MaxTreeDepth,
		"timeout", treePlannerConfig.PlanningTimeout)

	// === PHASE 2: Learning Infrastructure ===

	// 1. Shared Memory for inter-agent communication
	b.sharedMemory = agent.NewSharedMemory()
	b.agentRunner.SetSharedMemory(b.sharedMemory)
	logging.Debug("shared memory initialized")

	// 2. Example Store for few-shot learning
	if b.configDirErr == nil {
		var err error
		b.exampleStore, err = memory.NewExampleStore(b.configDir)
		if err != nil {
			logging.Warn("failed to create example store", "error", err)
		} else {
			memory.SeedDefaults(b.exampleStore)
			b.agentRunner.SetExampleStore(&exampleStoreAdapter{store: b.exampleStore})
			logging.Debug("example store initialized")
		}
	}

	// 3. Prompt Optimizer
	if b.configDirErr == nil {
		b.promptOptimizer = agent.NewPromptOptimizer(b.configDir)
		b.agentRunner.SetPromptOptimizer(b.promptOptimizer)
		logging.Debug("prompt optimizer initialized")
	}

	// 4. Smart Router with adaptive selection + model capability.
	// b.modelCapability was inferred once when the task router was built; reuse it.
	smartRouterCfg := router.DefaultSmartRouterConfig()
	smartRouterCfg.ModelCapability = b.modelCapability
	logging.Debug("model capability inferred", "provider", b.modelCapability.Provider, "tier", b.modelCapability.Tier.String())

	// Adapt for weaker models: self-review boost, weak model guidance, compact history.
	// Also activates when force_weak_optimizations is set in config — lets users opt
	// Strong-tier models (e.g. GLM 5.x) into weak-tier safeguards.
	weakMode := b.modelCapability.Tier < router.CapabilityStrong || b.cfg.Model.ForceWeakOptimizations
	if weakMode {
		if b.cfg.Tools.SmartValidation.SelfReviewThreshold > 2 &&
			(b.modelCapability.SelfReviewBoost || b.cfg.Model.ForceWeakOptimizations) {
			b.executor.SetSelfReviewThreshold(2)
		}
		b.agentRunner.SetWeakModelMode(true)
		if b.cfg.Model.ForceWeakOptimizations {
			logging.Info("force_weak_optimizations enabled — applying weak-tier safeguards to strong model",
				"model", b.cfg.Model.Name, "tier", b.modelCapability.Tier.String())
		}
	}

	b.smartRouter = router.NewSmartRouter(b.ctx, smartRouterCfg, b.executor, b.agentRunner, b.mainClient, b.workDir)
	if b.strategyOptimizer != nil {
		b.smartRouter.SetStrategyOptimizer(b.strategyOptimizer)
	}
	if b.exampleStore != nil {
		b.smartRouter.SetExampleStore(&routerExampleStoreAdapter{store: b.exampleStore})
	}
	logging.Debug("smart router initialized",
		"adaptive_enabled", smartRouterCfg.AdaptiveEnabled,
		"min_data_points", smartRouterCfg.MinDataPoints)

	return nil
}

// wireBackgroundTaskTools binds every tool that can start background work to
// the ONE task manager. Sharing it is what makes a background task visible to
// /tasks and reachable by task_output / kill_shell — those are unclonable
// singletons bound to this manager, so a tool holding a private manager makes
// its tasks write-only (the sub-agent bash-clone split-brain, v0.100.111).
//
// The ssh tool documents run_in_background in its schema, its description AND
// a worked example, but was never wired here — every attempt returned
// "background tasks not configured" since the feature shipped.
//
// A NEW background-capable tool belongs in this function, not scattered in
// initIntegrations.
func (b *Builder) wireBackgroundTaskTools() {
	if b.taskManager == nil || b.registry == nil {
		return
	}
	if bashTool, ok := b.registry.Get("bash"); ok {
		if bt, ok := bashTool.(*tools.BashTool); ok {
			bt.SetTaskManager(b.taskManager)
		}
	}
	if sshTool, ok := b.registry.Get("ssh"); ok {
		if st, ok := sshTool.(*tools.SSHTool); ok {
			st.SetTaskManager(b.taskManager)
		}
	}
}

// initIntegrations initializes optional feature integrations.
func (b *Builder) initIntegrations() error {
	b.wireBackgroundTaskTools()

	// Apply bash policy config (the task manager is bound above).
	if bashTool, ok := b.registry.Get("bash"); ok {
		if bt, ok := bashTool.(*tools.BashTool); ok {
			// Set unrestricted mode for bash tool (skip command validation)
			sandboxOff := !b.cfg.Tools.Bash.Sandbox
			permissionOff := !b.cfg.Permission.Enabled
			bt.SetUnrestrictedMode(sandboxOff && permissionOff)
			logging.Debug("bash tool configured",
				"sandbox", b.cfg.Tools.Bash.Sandbox,
				"unrestricted", sandboxOff && permissionOff,
				"blocked_commands", len(b.cfg.Tools.Bash.BlockedCommands))
		}
	}

	// Wire up path validation for read and edit tools
	if readTool, ok := b.registry.Get("read"); ok {
		if rt, ok := readTool.(*tools.ReadTool); ok {
			rt.SetWorkDir(b.workDir)
			// Wire context predictor for predictive file loading
			if b.contextPredictor != nil {
				rt.SetPredictor(b.contextPredictor)
			}
			// Wire proactive context provider (Claude-Code-style package
			// sibling + paired test auto-read). Disabled if user opted
			// out in config.
			if pc := b.cfg.Tools.ProactiveContext; pc.Enabled && !b.options.Bare {
				proactive := appcontext.NewProactiveReader(b.workDir, pc.MaxFiles, pc.MaxLinesPerFile)
				proactive.SetReader(b.automaticReader())
				rt.SetProactiveContext(proactive)
			}
		}
	}
	// The refactor tool globs from its workDir; unwired it resolved patterns
	// against the process CWD, which is only accidentally the workspace.
	if refactorTool, ok := b.registry.Get("refactor"); ok {
		if rt, ok := refactorTool.(*tools.RefactorTool); ok {
			rt.SetWorkDir(b.workDir)
		}
	}

	if editTool, ok := b.registry.Get("edit"); ok {
		if et, ok := editTool.(*tools.EditTool); ok {
			et.SetWorkDir(b.workDir)
			// Wire Read-before-Edit invariant. b.readTracker was created a
			// few lines above (shared with ReadTool) so both tools see the
			// same session record set.
			if b.readTracker != nil {
				et.SetReadTracker(b.readTracker)
			}
			et.SetRequireReadBeforeEdit(b.cfg.Tools.RequireReadBeforeEdit)
		}
	}

	if tool, ok := b.registry.Get("notebook_edit"); ok {
		editor := tool.(*tools.NotebookEditTool)
		editor.SetReadTracker(b.readTracker)
		editor.SetUndoManager(b.undoManager)
	}

	// Wire the same read-before guard onto the write tool (full-overwrite case),
	// sharing the read tracker with read/edit so a file read once counts for all.
	if writeTool, ok := b.registry.Get("write"); ok {
		if wt, ok := writeTool.(*tools.WriteTool); ok {
			if b.readTracker != nil {
				wt.SetReadTracker(b.readTracker)
			}
			wt.SetRequireReadBeforeOverwrite(b.cfg.Tools.RequireReadBeforeEdit)
		}
	}

	// Set additional allowed directories from config. One shared helper drives
	// every path-scoping tool (read/edit/write/.../refactor/semantic) — the
	// single source of truth also used by runtime /add-dir grants and sub-agent
	// clones. (Previously a 60-line per-tool copy that silently omitted refactor
	// and the semantic tools.)
	if len(b.cfg.Tools.AllowedDirs) > 0 {
		tools.SetAllowedDirsOnRegistry(b.registry, b.cfg.Tools.AllowedDirs)
		// Seed the agent runner so ISOLATED sub-agents inherit persisted +
		// --add-dir grants at boot (non-isolated agents share the foreground
		// registry above; isolated clones re-apply runner.grantedDirs, which is
		// otherwise empty until the first runtime /add-dir).
		if b.agentRunner != nil {
			b.agentRunner.SetGrantedDirs(b.cfg.Tools.AllowedDirs)
		}
	}

	// Wire up undo manager
	if writeTool, ok := b.registry.Get("write"); ok {
		if wt, ok := writeTool.(*tools.WriteTool); ok {
			wt.SetUndoManager(b.undoManager)
		}
	}
	if editTool, ok := b.registry.Get("edit"); ok {
		if et, ok := editTool.(*tools.EditTool); ok {
			et.SetUndoManager(b.undoManager)
		}
	}
	if batchTool, ok := b.registry.Get("batch"); ok {
		if bt, ok := batchTool.(*tools.BatchTool); ok {
			bt.SetUndoManager(b.undoManager)
		}
	}
	// Wire up undo manager for file operation tools
	if copyTool, ok := b.registry.Get("copy"); ok {
		if ct, ok := copyTool.(*tools.CopyTool); ok {
			ct.SetUndoManager(b.undoManager)
		}
	}
	if moveTool, ok := b.registry.Get("move"); ok {
		if mt, ok := moveTool.(*tools.MoveTool); ok {
			mt.SetUndoManager(b.undoManager)
		}
	}
	if deleteTool, ok := b.registry.Get("delete"); ok {
		if dt, ok := deleteTool.(*tools.DeleteTool); ok {
			dt.SetUndoManager(b.undoManager)
		}
	}
	if mkdirTool, ok := b.registry.Get("mkdir"); ok {
		if mt, ok := mkdirTool.(*tools.MkdirTool); ok {
			mt.SetUndoManager(b.undoManager)
		}
	}

	if b.options.Bare {
		b.executor.SetSessionID(b.session.ID)
		return nil
	}

	// Wire up agent runner to task tool
	runnerAdapter := &agentRunnerAdapter{runner: b.agentRunner}
	if taskTool, ok := b.registry.Get("task"); ok {
		if tt, ok := taskTool.(*tools.TaskTool); ok {
			tt.SetRunner(runnerAdapter)
			tt.SetAgentTypeProvider(b.agentTypeRegistry)
		}
	}

	// Wire up task_output tool
	if taskOutputTool, ok := b.registry.Get("task_output"); ok {
		if tot, ok := taskOutputTool.(*tools.TaskOutputTool); ok {
			tot.SetManager(b.taskManager)
			tot.SetRunner(runnerAdapter)
		}
	}

	// Wire up task_stop tool
	if taskStopTool, ok := b.registry.Get("task_stop"); ok {
		if tst, ok := taskStopTool.(*tools.TaskStopTool); ok {
			tst.SetManager(b.taskManager)
			tst.SetRunner(runnerAdapter)
		}
	}

	// Configure web search
	if webSearchTool, ok := b.registry.Get("web_search"); ok {
		if wst, ok := webSearchTool.(*tools.WebSearchTool); ok {
			if b.cfg.Web.SearchAPIKey != "" {
				wst.SetAPIKey(b.cfg.Web.SearchAPIKey)
			}
			switch b.cfg.Web.SearchProvider {
			case "google":
				wst.SetProvider(tools.SearchProviderGoogle)
				wst.SetGoogleCX(b.cfg.Web.GoogleCX)
			case "duckduckgo":
				wst.SetProvider(tools.SearchProviderDuckDuckGo)
			}
		}
	}

	// Wire up kill_shell tool
	if killShellTool, ok := b.registry.Get("kill_shell"); ok {
		if kst, ok := killShellTool.(*tools.KillShellTool); ok {
			kst.SetManager(b.taskManager)
		}
	}

	// Initialize memory store
	if b.cfg.Memory.Enabled && b.configDirErr == nil {
		memoryStore, err := memory.NewStore(b.configDir, b.workDir, b.cfg.Memory.MaxEntries)
		if err != nil {
			logging.Warn("failed to create memory store", "error", err)
		} else {
			if memoryTool, ok := b.registry.Get("memory"); ok {
				if mt, ok := memoryTool.(*tools.MemoryTool); ok {
					mt.SetStore(memoryStore)
					mt.SetAllowGlobal(b.cfg.Memory.AllowGlobal)
				}
			}
			// Store on app for /memory command access
			b.memStore = memoryStore
		}

		// Initialize error store for learning from errors (Phase 3)
		errorStore, err := memory.NewErrorStore(b.configDir)
		if err != nil {
			logging.Warn("failed to create error store", "error", err)
		} else {
			b.errorStore = errorStore
			b.agentRunner.SetErrorStore(errorStore)
			b.executor.SetErrorLearner(&errorLearnerAdapter{store: errorStore})
			logging.Debug("error store initialized for learning from errors")
		}
	}

	// Initialize project learning for memorize tool
	if b.workDir != "" {
		projectLearning, err := memory.GetSharedProjectLearning(b.workDir)
		if err != nil {
			logging.Debug("failed to create project learning", "error", err)
		} else {
			b.projectLearning = projectLearning
			if memorizeTool, ok := b.registry.Get("memorize"); ok {
				if mt, ok := memorizeTool.(*tools.MemorizeTool); ok {
					mt.SetLearning(projectLearning)
					logging.Debug("memorize tool wired with project learning")
				}
			}
			// Wire the same project-learning store into the `memory` tool so
			// `memory list` surfaces knowledge saved via `memorize` (the two
			// stores were previously blind to each other).
			if memoryTool, ok := b.registry.Get("memory"); ok {
				if mt, ok := memoryTool.(*tools.MemoryTool); ok {
					mt.SetLearning(projectLearning)
				}
			}
		}
	}

	// Wire context predictor to agent runner for enhanced error recovery
	automaticReader := b.automaticReader()
	if b.contextPredictor != nil {
		b.contextPredictor.SetReader(automaticReader)
		b.agentRunner.SetPredictor(&contextPredictorAdapter{predictor: b.contextPredictor})
		logging.Debug("context predictor wired to agent runner")

		// Also wire to context enricher for prediction-based enrichment
		if enricher := b.executor.GetContextEnricher(); enricher != nil {
			enricher.SetReader(automaticReader)
			enricher.SetPredictor(&contextPredictorToolsAdapter{predictor: b.contextPredictor})
			logging.Debug("context predictor wired to context enricher")
		}
	}

	// Use compact history strategy for weaker models (smaller effective context)
	if b.modelCapability != nil && b.modelCapability.Tier < router.CapabilityStrong && b.contextManager != nil {
		b.contextManager.SetSummaryStrategy(appcontext.CompactStrategy())
		logging.Debug("using compact summary strategy for model tier", "tier", b.modelCapability.Tier.String())
	}

	// Initialize search cache
	if b.cfg.Cache.Enabled {
		b.searchCache = cache.NewSearchCache(b.cfg.Cache.Capacity, b.cfg.Cache.TTL)
		if grepTool, ok := b.registry.Get("grep"); ok {
			if gt, ok := grepTool.(*tools.GrepTool); ok {
				gt.SetCache(b.searchCache)
			}
		}
		if globTool, ok := b.registry.Get("glob"); ok {
			if gt, ok := globTool.(*tools.GlobTool); ok {
				gt.SetCache(b.searchCache)
			}
		}
	}

	// Wire context predictor to search tools for predictive file loading
	if b.contextPredictor != nil {
		if grepTool, ok := b.registry.Get("grep"); ok {
			if gt, ok := grepTool.(*tools.GrepTool); ok {
				gt.SetPredictor(b.contextPredictor)
			}
		}
		if globTool, ok := b.registry.Get("glob"); ok {
			if gt, ok := globTool.(*tools.GlobTool); ok {
				gt.SetPredictor(b.contextPredictor)
			}
		}
	}

	// Initialize rate limiter
	if b.cfg.RateLimit.Enabled {
		b.rateLimiter = ratelimit.NewLimiter(ratelimit.Config{
			Enabled:           true,
			RequestsPerMinute: b.cfg.RateLimit.RequestsPerMinute,
			TokensPerMinute:   b.cfg.RateLimit.TokensPerMinute,
			BurstSize:         b.cfg.RateLimit.BurstSize,
		})
		b.mainClient.SetRateLimiter(b.rateLimiter)
	}

	// Initialize audit logger
	if b.cfg.Audit.Enabled && b.configDirErr == nil {
		auditLogger, err := audit.NewLogger(b.configDir, b.session.ID, audit.Config{
			Enabled:       true,
			MaxEntries:    b.cfg.Audit.MaxEntries,
			MaxResultLen:  b.cfg.Audit.MaxResultLen,
			RetentionDays: b.cfg.Audit.RetentionDays,
		})
		if err != nil {
			logging.Warn("failed to create audit logger", "error", err)
		} else {
			b.auditLogger = auditLogger
			b.executor.SetAuditLogger(auditLogger)
			// Cleanup old audit files at startup
			if removed, err := auditLogger.CleanupOldFiles(); err != nil {
				logging.Debug("failed to cleanup old audit files", "error", err)
			} else if removed > 0 {
				logging.Debug("cleaned up old audit files", "removed", removed)
			}
		}
	}
	b.executor.SetSessionID(b.session.ID)

	// Initialize file watcher
	if b.cfg.Watcher.Enabled {
		gitIgnore := git.NewGitIgnore(b.workDir)
		_ = gitIgnore.Load()
		fileWatcher, err := watcher.NewWatcher(b.workDir, gitIgnore, watcher.Config{
			Enabled:    true,
			DebounceMs: b.cfg.Watcher.DebounceMs,
			MaxWatches: b.cfg.Watcher.MaxWatches,
		})
		if err != nil {
			logging.Warn("failed to create file watcher", "error", err)
		} else {
			b.fileWatcher = fileWatcher
		}
	}

	b.wirePlanTools()

	// Wire up shared_memory tool (Phase 2)
	if smt, ok := b.registry.Get("shared_memory"); ok {
		if t, ok := smt.(*tools.SharedMemoryTool); ok {
			if b.sharedMemory != nil {
				// Create adapter for shared memory
				adapter := &sharedMemoryToolAdapter{memory: b.sharedMemory}
				t.SetMemory(adapter)
				logging.Debug("shared_memory tool wired")
			}
		}
	}

	// The coordinate tool's coordinator factory is wired in wireDependencies
	// (PHASE 5), where the App exists — each per-call coordinator's
	// task-start/complete callbacks must feed app.sendAgentTreeUpdateFrom.

	if err := b.initMCP(); err != nil {
		return err
	}
	b.options.Lifecycle.Phase("lsp_discovery")
	if err := b.initLSP(); err != nil {
		return err
	}
	b.options.Lifecycle.Phase("integrations_init")

	return nil
}

// wirePlanTools keeps every plan-management tool on the same live manager and
// shared exact-change undo history.
func (b *Builder) wirePlanTools() {
	if enterPlanTool, ok := b.registry.Get("enter_plan_mode"); ok {
		if ept, ok := enterPlanTool.(*tools.EnterPlanModeTool); ok {
			ept.SetManager(b.planManager)
		}
	}
	if updateProgressTool, ok := b.registry.Get("update_plan_progress"); ok {
		if upt, ok := updateProgressTool.(*tools.UpdatePlanProgressTool); ok {
			upt.SetManager(b.planManager)
		}
	}
	if getPlanStatusTool, ok := b.registry.Get("get_plan_status"); ok {
		if gpst, ok := getPlanStatusTool.(*tools.GetPlanStatusTool); ok {
			gpst.SetManager(b.planManager)
		}
	}
	if exitPlanTool, ok := b.registry.Get("exit_plan_mode"); ok {
		if ept, ok := exitPlanTool.(*tools.ExitPlanModeTool); ok {
			ept.SetManager(b.planManager)
		}
	}
	if undoPlanTool, ok := b.registry.Get("undo_plan"); ok {
		if upt, ok := undoPlanTool.(*tools.UndoPlanTool); ok {
			upt.SetManager(b.planManager)
			upt.SetUndoManager(b.undoManager)
		}
	}
	if redoPlanTool, ok := b.registry.Get("redo_plan"); ok {
		if rpt, ok := redoPlanTool.(*tools.RedoPlanTool); ok {
			rpt.SetManager(b.planManager)
			rpt.SetUndoManager(b.undoManager)
		}
	}
}

// glmWebSearchServer returns the MCP server config for the GLM Coding Plan web
// search (verified live at this endpoint; tool: web_search_prime). First-party
// to the user's own Z.AI account, so permission_level "low" (matches the
// built-in read-only web_search). Enabled via web.glm_search; the GLM key is
// reused (never re-entered) and injected as the Authorization header.
func glmWebSearchServer(glmKey string) config.MCPServerConfig {
	return config.MCPServerConfig{
		Name:            "web-search-prime",
		Transport:       "http",
		URL:             "https://api.z.ai/api/mcp/web_search_prime/mcp",
		Headers:         map[string]string{"Authorization": "Bearer " + glmKey},
		AutoConnect:     true,
		PermissionLevel: "low",
	}
}

// resolveGLMKey loads the credential exactly like the GLM model client:
// environment first, then api.glm_key, then the legacy api.api_key fallback.
// Keeping MCP search on the same path avoids the surprising state where chat
// works with GOKIN_GLM_KEY but web.glm_search silently has no credential.
func resolveGLMKey(cfg *config.Config) *security.LoadedKey {
	if cfg == nil {
		return security.GetProviderKey(nil, "", "")
	}
	p := config.GetProvider("glm")
	if p == nil {
		return security.GetProviderKey(nil, "", "")
	}
	return security.GetProviderKey(p.EnvVars, p.GetKey(&cfg.API), cfg.API.LegacyKeyFor("glm"))
}

// initMCP wires up the Model Context Protocol manager when `mcp.enabled: true`.
//
// The manager is created even with an empty `mcp.servers` list — otherwise
// `/mcp add NAME stdio CMD ...` can never bootstrap a server, because the
// command's nil-manager branch will (incorrectly) tell the user MCP is
// disabled. Empty `ConnectAll` is a documented no-op (returns nil with no
// servers), so this costs nothing in the "enabled but unused" path.
//
// When `mcp.enabled: false` (the default) this is a no-op and `b.mcpManager`
// stays nil; `commands/mcp.go` checks for that and surfaces the disabled hint.
func (b *Builder) initMCP() error {
	if b.options.Bare || b.cfg.Bare {
		return nil
	}
	b.wireMCPAdminTool()
	servers := b.cfg.MCP.Servers
	if !b.cfg.MCP.Enabled {
		servers = nil
	}
	glmAdded := false
	// web.glm_search: one-flag enable for the GLM Coding Plan web search MCP
	// server, wired to the stored GLM key. The flag IS the opt-in, so it works
	// even when mcp.enabled is false.
	if b.cfg.Web.GLMSearch {
		if loadedKey := resolveGLMKey(b.cfg); loadedKey.IsSet() {
			servers = append(append([]config.MCPServerConfig(nil), servers...), glmWebSearchServer(loadedKey.Value))
			glmAdded = true
		} else {
			logging.Warn("web.glm_search is enabled but no GLM key is set — set GOKIN_GLM_KEY, GLM_API_KEY, or api.glm_key")
		}
	}

	pluginConfigs, err := mcp.LoadClaudePluginServers(b.hooksManager, b.workDir, b.cfg.MCP.Enabled)
	if err != nil {
		return fmt.Errorf("load plugin MCP servers: %w", err)
	}
	if !b.cfg.MCP.Enabled {
		active := pluginConfigs[:0]
		for _, cfg := range pluginConfigs {
			if cfg.PluginExplicitlyEnabled() {
				active = append(active, cfg)
			}
		}
		pluginConfigs = active
	}
	if !b.cfg.MCP.Enabled && !glmAdded && len(pluginConfigs) == 0 {
		return nil
	}

	mcpConfigs := make([]*mcp.ServerConfig, 0, len(servers))
	permLevels := make(map[string]string, len(servers))
	for index, s := range servers {
		mcpConfigs = append(mcpConfigs, &mcp.ServerConfig{
			BuiltIn:         glmAdded && index == len(servers)-1,
			Name:            s.Name,
			Transport:       s.Transport,
			Command:         s.Command,
			Args:            s.Args,
			Env:             s.Env,
			URL:             s.URL,
			Headers:         s.Headers,
			OAuth:           s.OAuth,
			AutoConnect:     s.AutoConnect,
			Timeout:         s.Timeout,
			MaxRetries:      s.MaxRetries,
			RetryDelay:      s.RetryDelay,
			ToolPrefix:      s.ToolPrefix,
			PermissionLevel: s.PermissionLevel,
			AllowedTools:    append([]string(nil), s.AllowedTools...),
			Paused:          s.Paused,
		})
		permLevels[s.Name] = s.PermissionLevel
	}
	for _, cfg := range pluginConfigs {
		for _, existing := range mcpConfigs {
			if existing.Name == cfg.Name {
				return fmt.Errorf("plugin MCP server %q conflicts with a native server", cfg.Name)
			}
		}
		mcpConfigs = append(mcpConfigs, cfg)
		permLevels[cfg.Name] = cfg.PermissionLevel
	}

	b.mcpManager = mcp.NewManager(mcpConfigs)
	// Install the tools-changed dispatcher BEFORE ConnectAll so that any
	// notification arriving during initial connect handshakes is captured
	// (queued if App not yet ready, delivered otherwise).
	b.mcpManager.SetToolsChangedCallback(b.dispatchMCPToolsChanged)
	b.mcpManager.SetElicitationHandler(func(ctx context.Context, server string, request *mcp.ElicitationRequest) (*mcp.ElicitationResult, error) {
		b.mcpDispatchMu.Lock()
		app := b.mcpDispatchApp
		b.mcpDispatchMu.Unlock()
		if app == nil {
			return &mcp.ElicitationResult{Action: "cancel"}, nil
		}
		return app.handleMCPElicitation(ctx, server, request)
	})
	b.mcpManager.SetElicitationCompletedCallback(func(server string) {
		b.mcpDispatchMu.Lock()
		app := b.mcpDispatchApp
		b.mcpDispatchMu.Unlock()
		if app != nil && app.hasProgram() {
			app.safeSendToProgram(ui.StreamTextMsg(fmt.Sprintf("MCP server %q reports that the browser interaction is complete. You can retry the original operation.\n", server)))
		}
	})
	if len(pluginConfigs) > 0 {
		b.mcpManager.StartPluginPolicyWatch(b.ctx, b.hooksManager, b.workDir, b.cfg.MCP.Enabled)
	}

	autoCount := 0
	for _, cfg := range mcpConfigs {
		if cfg.AutoConnect {
			autoCount++
		}
	}

	var connectErr error
	b.options.Lifecycle.Phase("mcp_connect")
	if err := b.mcpManager.ConnectAll(b.ctx); err != nil {
		connectErr = err
		logging.Warn("some MCP servers failed to connect", "error", err)
		// Continue - graceful degradation
	}

	connected := len(b.mcpManager.GetConnectedServers())
	toolCount := len(b.mcpManager.GetTools())
	switch {
	case autoCount == 0 && len(mcpConfigs) == 0:
		b.mcpConnectSummary = "MCP enabled — no servers configured yet. Use `/mcp add NAME stdio CMD …`."
	case autoCount > 0 && connectErr != nil:
		b.mcpConnectSummary = fmt.Sprintf("MCP: %d/%d servers connected, %d tools — some servers failed",
			connected, autoCount, toolCount)
	case autoCount > 0 && connected > 0:
		b.mcpConnectSummary = fmt.Sprintf("MCP: %d/%d servers connected, %d tools", connected, autoCount, toolCount)
	}

	// Register MCP tools into the registry and apply per-server risk
	// overrides so the permission layer routes prompts according to each
	// server's configured trust tier instead of the default RiskMedium.
	if b.registry != nil {
		for _, tool := range b.mcpManager.GetTools() {
			if err := b.registry.Register(tool); err != nil {
				logging.Warn("failed to register MCP tool",
					"tool", tool.Name(), "error", err)
				continue
			}
			if mt, ok := tool.(*mcp.MCPTool); ok {
				if lvl, known := permLevels[mt.GetServerName()]; known {
					permission.SetToolRiskOverride(tool.Name(), permission.ParseRiskLevel(lvl))
				}
			}
		}

		if b.mainClient != nil {
			b.mainClient.SetTools(b.registry.GeminiTools())
		}
	}

	if connected > 0 && b.cfg.MCP.HealthCheckInterval > 0 {
		b.mcpManager.StartHealthCheck(b.ctx, b.cfg.MCP.HealthCheckInterval)
		logging.Debug("MCP health check started", "interval", b.cfg.MCP.HealthCheckInterval)
	}

	// Wire the model-facing mcp_admin tool's inspection callbacks. We do this
	// here (rather than in initIntegrations) so we have the live manager in
	// scope. The tool is registered with nil callbacks at registry build, so
	// no NPE if MCP is disabled — it falls back to the disabled-hint.
	b.wireMCPAdminTool()

	logging.Debug("MCP initialized",
		"servers", len(mcpConfigs),
		"tools", toolCount)

	return nil
}

// wireMCPAdminTool injects MCP inspection + mutation callbacks into the
// mcp_admin tool so the model can answer setup questions ("is MCP on?",
// "which servers?", "why isn't my github MCP tool showing up?") AND act on
// requests like "add a github MCP server" without the user typing /mcp
// themselves.
//
// Safe when the tool isn't registered (lookup fails silently) or when MCP
// is disabled (callbacks reference b.mcpManager which is nil — the tool's
// `enabled` predicate gates read paths; write paths short-circuit via the
// MCPAddCore/MCPRemoveCore `mgr == nil` guard).
// wireLoopControlTool injects the loops-manager operations into the
// loop_control tool (mcp_admin pattern) so the MODEL can list/pause/resume/
// stop the user's background loops from chat. Safe when the tool isn't
// registered or loops are disabled (nil manager -> callbacks left nil -> the
// tool returns its "not wired" hint).
func (b *Builder) wireLoopControlTool(app *App) {
	if b.registry == nil || b.loopManager == nil {
		return
	}
	tool, ok := b.registry.Get("loop_control")
	if !ok {
		return
	}
	lc, ok := tool.(*tools.LoopControlTool)
	if !ok {
		return
	}
	mgr := b.loopManager
	lc.SetCallbacks(
		func() []tools.LoopControlInfo {
			var out []tools.LoopControlInfo
			for _, l := range mgr.List() {
				out = append(out, tools.LoopControlInfo{
					ID:     l.ID,
					Task:   l.Task,
					Status: string(l.Status),
				})
			}
			return out
		},
		mgr.Pause,
		mgr.Resume,
		func(id string) error {
			if err := mgr.Stop(id); err != nil {
				return err
			}
			// Stop is terminal — also kill the in-flight iteration so "останови
			// loop" stops the work the user is watching NOW (pause stays
			// graceful by design). Nil-checked inside: the loop runner is
			// created later, in App.Run.
			app.CancelInFlightLoopIteration(id)
			return nil
		},
	)
}

func (b *Builder) wireMCPAdminTool() {
	if b.registry == nil {
		return
	}
	tool, ok := b.registry.Get("mcp_admin")
	if !ok {
		return
	}
	admin, ok := tool.(*tools.MCPAdminTool)
	if !ok {
		return
	}
	currentManager := func() *mcp.Manager {
		if app := b.cachedApp; app != nil {
			return app.GetMCPManager()
		}
		return b.mcpManager
	}
	admin.SetCallbacks(
		func() string {
			return mcp.FormatList(currentManager())
		},
		func(name string) string {
			return mcp.FormatStatus(currentManager(), name)
		},
		func() bool {
			return currentManager() != nil
		},
	)
	admin.SetMutationCallbacks(
		func(ctx context.Context, params tools.MCPAddParams) (string, error) {
			if app := b.cachedApp; app != nil {
				return commands.MCPAddForApp(ctx, currentManager(), app, commands.MCPAddParams{
					Name: params.Name, Transport: params.Transport, Command: params.Command,
					Args: append([]string(nil), params.Args...), URL: params.URL,
				})
			}
			return commands.MCPAddCore(ctx, currentManager(), b.cfg, b.registry, b.mainClient, commands.MCPAddParams{
				Name:      params.Name,
				Transport: params.Transport,
				Command:   params.Command,
				Args:      append([]string(nil), params.Args...),
				URL:       params.URL,
			})
		},
		func(name string) (string, error) {
			if app := b.cachedApp; app != nil {
				return commands.MCPRemoveForApp(currentManager(), app, name)
			}
			return commands.MCPRemoveCore(currentManager(), b.cfg, b.registry, b.mainClient, name)
		},
	)
	admin.SetControlCallbacks(
		func(enable bool) (string, error) {
			if app := b.cachedApp; app != nil {
				if enable {
					return commands.MCPEnableForApp(app)
				}
				return commands.MCPDisableForApp(app)
			}
			return "", fmt.Errorf("app not initialised")
		},
		func(name string, paused bool) (string, error) {
			if app := b.cachedApp; app != nil {
				if paused {
					return commands.MCPPauseForApp(context.Background(), currentManager(), app, name)
				}
				return commands.MCPResumeForApp(context.Background(), currentManager(), app, name)
			}
			return "", fmt.Errorf("app not initialised")
		},
		func(ctx context.Context, params tools.MCPAddParams) (string, error) {
			if app := b.cachedApp; app != nil {
				return commands.MCPEditForApp(ctx, currentManager(), app, params.Name, commands.MCPAddParams{
					Transport: params.Transport, Command: params.Command,
					Args: append([]string(nil), params.Args...), URL: params.URL,
				})
			}
			return "", fmt.Errorf("app not initialised")
		},
		func(presetName string) (string, error) {
			if app := b.cachedApp; app != nil {
				return commands.MCPPresetAddForApp(context.Background(), currentManager(), app, presetName)
			}
			return "", fmt.Errorf("app not initialised")
		},
	)
	admin.SetResourceCallbacks(
		func() string {
			return mcp.FormatResources(currentManager())
		},
		func(ctx context.Context, uri string) (string, error) {
			manager := currentManager()
			if manager == nil {
				return "", fmt.Errorf("MCP is not initialised")
			}
			text, server, err := manager.ReadResource(ctx, uri)
			if err != nil {
				return "", err
			}
			if text == "" {
				return fmt.Sprintf("[resource %s on %s returned no text content]", uri, server), nil
			}
			return fmt.Sprintf("Resource %s (from %s):\n\n%s", uri, server, text), nil
		},
	)
	admin.SetPromptCallbacks(
		func() string {
			return mcp.FormatPrompts(currentManager())
		},
		func(ctx context.Context, name string, arguments map[string]any) (string, error) {
			manager := currentManager()
			if manager == nil {
				return "", fmt.Errorf("MCP is not initialised")
			}
			text, server, err := manager.GetPrompt(ctx, name, arguments)
			if err != nil {
				return "", err
			}
			if text == "" {
				return fmt.Sprintf("[prompt %s on %s returned no content]", name, server), nil
			}
			return fmt.Sprintf("Prompt %s (from %s):\n\n%s", name, server, text), nil
		},
	)
	logging.Debug("mcp_admin tool wired")
}

// initUI creates and configures the TUI model.
func (b *Builder) initUI() error {
	b.tuiModel = ui.NewModel()
	b.tuiModel.SetKeyboardProfile(b.cfg.UI.Keybindings)
	b.tuiModel.SetShowTokens(b.cfg.UI.ShowTokenUsage)
	b.tuiModel.SetReducedMotion(b.cfg.UI.ReducedMotion)

	b.tuiModel.SetBellEnabled(b.cfg.UI.Bell)
	b.tuiModel.SetMarkdownRendering(b.cfg.UI.MarkdownRendering)

	b.tuiModel.SetProviderModels(runtimeProviderForConfig(b.cfg), b.cfg.Model.Name)
	b.tuiModel.SetCurrentModel(b.cfg.Model.Name)

	// Set version for display in status bar
	if b.cfg.Version != "" {
		b.tuiModel.SetVersion(b.cfg.Version)
	}

	if b.projectInfo.Type != appcontext.ProjectTypeUnknown {
		b.tuiModel.SetProjectInfo(b.projectInfo.Type.String(), b.projectInfo.Name)
	}

	// Set git branch for status bar display
	if !b.options.Bare {
		b.tuiModel.SetGitBranch(b.gitProbes.GetCurrentBranch(b.workDir))
		executor, launchDir := b.executor, b.workDir
		b.tuiModel.SetGitWorkspaceReader(func() (string, string) {
			dir := launchDir
			if executor != nil {
				if active := executor.WorkspaceBinding().WorkDir; active != "" {
					dir = active
				}
			}
			return dir, git.GetCurrentBranch(dir)
		})
	}

	return nil
}

// wireDependencies sets up callbacks and inter-component connections.
func (b *Builder) wireDependencies() error {
	app := b.assembleApp()
	if app.deferredHybrid != nil {
		app.deferredHybrid.SetCallHandler(app.handleRLMCall)
		app.deferredHybrid.SetPromptChangedCallback(app.refreshSystemInstruction)
	}
	if app.replManager != nil {
		app.replManager.SetCallHandler(app.handleRLMCall)
	}
	if app.registry != nil {
		if registered, ok := app.registry.Get("harness"); ok {
			if harnessTool, ok := registered.(*tools.HarnessTool); ok {
				harnessTool.SetPromptChangedCallback(app.refreshSystemInstruction)
			}
		}
	}

	// loop_control's stop must ALSO cancel an in-flight iteration, which needs
	// the App (the loop runner is created later, in App.Run) — so the wiring
	// lives here, not in initMCP where the sibling mcp_admin wiring runs.
	b.wireLoopControlTool(app)

	// Seed the directory-access snapshot (config-persisted + any --add-dir dirs)
	// before the boot turn-context push below, so the model's first turn already
	// knows which directories it can reach.
	app.applyGrantedDirsToTools()
	app.ensureSDKRootBaseline()

	if app.promptBuilder != nil {
		app.promptBuilder.SetGlobalMemoryEnabled(b.cfg.Memory.AllowGlobal)
		if b.memStore != nil && b.cfg.Memory.AutoInject {
			app.promptBuilder.SetMemoryStore(b.memStore)
		}
		if b.projectLearning != nil {
			app.promptBuilder.SetProjectLearning(b.projectLearning)
		}
		if b.workingMemory != nil {
			app.promptBuilder.SetWorkingMemory(b.workingMemory)
		}
		// Re-assert provider selection in case assembleApp picked up a
		// late-bound model/provider value (e.g., set via CLI flag, not yaml).
		lateProvider := runtimeProviderForConfig(b.cfg)
		app.promptBuilder.SetProvider(lateProvider)
		app.promptBuilder.SetPrefixCachingEnabled(appcontext.ProviderSupportsPrefixCaching(lateProvider))
	}
	if app.sessionMemory != nil && b.projectLearning != nil {
		app.sessionMemory.SetProjectLearning(b.projectLearning)
	}

	// Plan-mode gate: executor consults this predicate before running any
	// tool. Prevents a hallucinated write/bash call from bypassing the
	// schema filter. Must be installed AFTER app is assembled so the
	// callback closes over the final *App pointer.
	if app.executor != nil {
		app.executor.SetPlanModeCheck(app.IsPlanningModeEnabled)
	}

	// Set up status callback for clients
	statusCb := &appStatusCallback{app: app}
	attachStatusCallback(b.mainClient, statusCb)

	// Notify UI on MCP health changes. Rate-limited per server so a flapping
	// server can't flood the status area with cascading toasts.
	if b.mcpManager != nil {
		healthToasts := newHealthToastLimiter()
		app.configureMCPTasks(b.mcpManager)
		b.mcpManager.SetHealthChangeCallback(func(name string, healthy bool) {
			if !healthToasts.ShouldEmit(name, time.Now()) {
				return
			}
			if healthy {
				app.safeSendToProgram(ui.StatusUpdateMsg{
					Type:    ui.StatusStreamResume,
					Message: fmt.Sprintf("MCP server %q reconnected", name),
				})
			} else {
				app.safeSendToProgram(ui.StatusUpdateMsg{
					Type:    ui.StatusRecoverableError,
					Message: fmt.Sprintf("MCP server %q disconnected", name),
				})
			}
		})

		// Publish the App to the already-installed tools-changed dispatcher
		// and drain any events that arrived during startup (between
		// ConnectAll and App creation).
		b.mcpDispatchMu.Lock()
		b.mcpDispatchApp = app
		pending := b.mcpPendingToolsChanged
		b.mcpPendingToolsChanged = nil
		b.mcpDispatchMu.Unlock()
		for _, name := range pending {
			// Registry-level reconciliation only; UI isn't up yet for toasts.
			app.SyncMCPToolsForServer(name)
		}
	}

	// Set up executor handler
	// Executor handler = shared bookkeeping + TUI presenter. The shared
	// half (journal, heartbeat, response metadata, plan-step effects) lives
	// in buildExecutionHandler so headless and interactive modes can't
	// drift — see agent_events.go.
	app.setPresenter(&tuiPresenter{app: app})
	if b.projectMemory != nil {
		b.executor.SetPathRuleLookup(b.projectMemory.InstructionsForFile)
	}
	b.executor.SetHandler(app.buildExecutionHandler(b.projectMemory))

	// Wire pin_context: updater must be set BEFORE LoadPersistedPin —
	// LoadPersistedPin short-circuits when updater is nil, which meant
	// a previously-pinned .gokin/pinned_context.md was silently dropped
	// on startup. And without the updater, Execute() returned "pinned
	// context not supported by this agent" to the model — a silent
	// capability failure the model would report as "I don't have pin".
	if pinTool, ok := b.registry.Get("pin_context"); ok {
		if pt, ok := pinTool.(*tools.PinContextTool); ok {
			pt.SetWorkDir(b.workDir)
			if app.promptBuilder != nil {
				pt.SetUpdater(app.promptBuilder.SetPinnedContent)
			}
			pt.LoadPersistedPin()
		}
	}

	// Wire history_search: same class of bug as pin_context. Tool ships
	// in the ToolSetMemory declaration (always available), but
	// without this getter it returns "history search not supported by
	// this agent" — a silent false negative the model reports as
	// "I can't search history".
	if histTool, ok := b.registry.Get("history_search"); ok {
		if hs, ok := histTool.(*tools.HistorySearchTool); ok {
			if app.session != nil {
				hs.SetHistoryGetter(app.session.GetHistory)
			}
		}
	}

	// Wire session memory update notifications. Session memory travels as
	// per-turn context (NOT the cached system prefix) — push the fresh
	// snapshot to the client instead of invalidating the prompt builder,
	// which would re-bill the whole prefix on caching providers.
	if app.sessionMemory != nil {
		app.sessionMemory.SetOnUpdate(func() {
			app.persistSessionMemory()
			app.pushTurnContext()
			app.safeSendToProgram(ui.LearningInsightMsg{Message: "Session memory updated"})
		})
		// Surfaces a FAILED LLM-backed extraction — previously Debug-log only,
		// so a degraded provider on a quota-limited plan (GLM's 5h cap) could
		// silently spend a real ~30s API call every 3rd qualifying turn with
		// zero on-screen signal, and /cost never attributed it either.
		app.sessionMemory.SetOnExtractionFailed(func(extractErr error) {
			app.safeSendToProgram(ui.StatusUpdateMsg{
				Type:    ui.StatusWarning,
				Message: "Session-memory summarization failed — using a quicker fallback",
			})
			logging.Warn("session memory LLM extraction failed (surfaced to UI)", "error", extractErr)
		})
	}

	// Set up TUI callbacks
	b.tuiModel.SetCallbacks(app.handleSubmit, app.handleQuit)
	b.tuiModel.SetReferenceAccessCheck(app.isDirAccessAllowed)
	b.tuiModel.SetWorkDir(b.workDir)
	if b.commandHandler != nil {
		b.tuiModel.SetCommandAliases(b.commandHandler.Aliases())
	}
	// Surface file-based commands in autocomplete with their source.
	if len(b.fileCommands) > 0 {
		infos := make([]ui.CommandInfo, 0, len(b.fileCommands))
		for _, fc := range b.fileCommands {
			infos = append(infos, ui.CommandInfo{
				Name:        fc.Name(),
				Description: fc.Description(),
				Category:    "Custom",
				Usage:       fc.Usage(),
			})
		}
		b.tuiModel.AddCommands(infos)
	}
	b.tuiModel.SetPermissionCallback(app.handlePermissionDecision)
	b.tuiModel.SetQuestionCallbackWithID(app.handleQuestionAnswer)
	b.tuiModel.SetPlanApprovalCallbackWithID(app.handlePlanApproval)
	b.tuiModel.SetModelPickerCallbacks(app.handleOllamaList, app.handleModelSelect)
	b.tuiModel.SetSettingToggleCallbackWithID(app.handleSettingToggle)
	b.tuiModel.SetOpenSettingsCallback(app.openSettingsModal)
	b.tuiModel.SetProviderLoginCallbacks(func(provider string) bool {
		cfg := app.snapshotConfig()
		return cfg != nil && cfg.API.HasProvider(provider)
	}, commands.ValidateLoginKey, app.handleKeyEntrySubmit)
	b.tuiModel.SetDiffDecisionCallbackWithID(app.handleDiffDecision)
	b.tuiModel.SetMultiDiffDecisionCallbackWithID(app.handleMultiDiffDecision)

	// Set up cancel callback for ESC interrupt
	b.tuiModel.SetCancelCallback(app.CancelProcessing)
	b.tuiModel.SetIdleAsyncHookCancelCallback(app.cancelIdleAsyncHooks)

	// Set up plan approval with feedback callback
	b.tuiModel.SetPlanApprovalWithFeedbackCallbackWithID(app.handlePlanApprovalWithFeedback)

	// Set up permissions toggle callback and initial state
	b.tuiModel.SetPermissionsEnabled(b.cfg.Permission.Enabled)
	b.tuiModel.SetPermissionsToggleCallback(app.TogglePermissions)
	b.tuiModel.SetCompactMode(b.cfg.UI.CompactMode)
	b.tuiModel.SetModelRoundTimeout(b.cfg.Tools.ModelRoundTimeout)

	// Set up sandbox toggle callback and initial state
	b.tuiModel.SetSandboxEnabled(b.cfg.Tools.Bash.Sandbox)
	b.tuiModel.SetSandboxToggleCallback(app.ToggleSandbox, app.GetSandboxState)

	// Set up planning mode toggle callback (async to avoid blocking UI)
	b.tuiModel.SetPlanningModeToggleCallback(app.TogglePlanningModeAsync)
	// Shift+Tab uses the session-mode cycle (Normal → Plan → YOLO → Normal)
	// by default when this callback is set. The plan-only toggle above is
	// kept as a fallback for contexts that only want binary plan toggle.
	b.tuiModel.SetSessionModeCycleCallback(app.CycleSessionModeAsync)

	// Set up command palette integration
	hasAuth := config.AnyProviderHasKey(&b.cfg.API)
	paletteCtx := commands.NewPaletteContext(b.workDir, hasAuth)
	paletteProvider := commands.NewPaletteProvider(b.commandHandler, paletteCtx)
	b.tuiModel.SetPaletteProvider(paletteProvider)
	b.tuiModel.RegisterPaletteActions()

	// AgentRunner owns delegated/router agents, not the foreground conversation.
	// A global plan-approved callback here used to let any nested agent clear the
	// App session (and invalidate the outer turn) while building its private tree
	// plan. Foreground plan-context replacement is handled transactionally by the
	// App plan pipeline; delegated agents keep their context isolated.

	// Set up context compaction notifications
	if b.contextManager != nil {
		b.contextManager.OnCompact = func(oldTokens, newTokens, removedMessages int, reason string) {
			if app.tui != nil {
				saved := oldTokens - newTokens
				msg := fmt.Sprintf("✂️ Context Compacted (%s) - Saved %d tokens.", reason, saved)
				app.tui.AddSystemMessage(msg)
			}
		}
		b.contextManager.OnOptimizeStart = func(reason string) {
			if app.hasProgram() {
				app.safeSendToProgram(ui.StatusUpdateMsg{
					Type:    ui.StatusInfo,
					Message: fmt.Sprintf("Optimizing context (%s)...", reason),
				})
			}
		}
		// Surfaces a background compaction attempt's FAILURE — previously
		// invisible (Warn-log only) on every trigger path. Real-world impact:
		// on a quota-limited provider (GLM's 5h cap), a degraded endpoint can
		// make every threshold-crossing turn silently retry a failing
		// summarization call — burning quota with zero on-screen signal while
		// context keeps growing toward EmergencyTruncate/overflow.
		b.contextManager.OnOptimizeFailed = func(reason string, optErr error) {
			if app.hasProgram() {
				app.safeSendToProgram(ui.StatusUpdateMsg{
					Type:    ui.StatusWarning,
					Message: fmt.Sprintf("Context compaction (%s) failed — context will keep growing until it succeeds", reason),
				})
			}
			logging.Warn("context optimization failed (surfaced to UI)", "reason", reason, "error", optErr)
		}
	}

	// Hook runtime visibility (deferred round-14 #6): the manager's SetHandler
	// seam existed since v0.95.0 with ZERO production callers, so a
	// user-configured post_tool/on_error hook could fail forever (typo'd
	// command, missing binary) with no signal anywhere — the executor discards
	// Run's results. onHookResult toasts once per failing streak per hook
	// (see hooks_visibility.go); the manager's own Warn log is the headless
	// backstop.
	if b.hooksManager != nil {
		b.hooksManager.SetHandler(app.onHookResult)
	}

	// Set up background task tracking callbacks for UI
	b.agentRunner.SetOnAgentStart(func(id, agentType, description string) {
		if app.hasProgram() {
			// Truncate description if too long
			desc := description
			if runes := []rune(desc); len(runes) > 50 {
				desc = string(runes[:47]) + "..."
			}
			app.safeSendToProgram(ui.BackgroundTaskMsg{
				ID:          id,
				Type:        "agent",
				Description: desc,
				Status:      "running",
			})
		}
	})
	b.agentRunner.SetOnAgentComplete(func(id string, result *agent.AgentResult) {
		if app.hasProgram() {
			status := "completed"
			if result != nil {
				switch result.Status {
				case agent.AgentStatusFailed:
					status = "failed"
				case agent.AgentStatusCancelled:
					status = "cancelled"
				}
			}
			summary := ""
			if result != nil {
				summary = subAgentCompletionSummary(result.Output, result.Error, result.Status == agent.AgentStatusFailed, 56)
			}
			app.safeSendToProgram(ui.BackgroundTaskMsg{
				ID:      id,
				Type:    "agent",
				Status:  status,
				Summary: summary,
			})
		}

		// Send native notification on agent completion
		nm := app.executor.GetNotificationManager()
		if nm != nil {
			if result != nil && result.Status == agent.AgentStatusFailed {
				nm.NotifyError("agent", "Task failed", result.Error)
			} else {
				nm.NotifySuccess("agent", "Task completed", nil, 0)
			}
		}

		// Inject completion notification for model awareness
		if result != nil {
			var msg string
			switch result.Status {
			case agent.AgentStatusCompleted:
				output := result.Output
				if runes := []rune(output); len(runes) > 500 {
					output = string(runes[:500]) + "..."
				}
				msg = fmt.Sprintf("Background agent %s (%s) completed in %s. Output: %s",
					id, result.Type, result.Duration.Round(time.Millisecond), output)
			case agent.AgentStatusFailed:
				msg = fmt.Sprintf("Background agent %s (%s) failed: %s",
					id, result.Type, result.Error)
			case agent.AgentStatusCancelled:
				msg = fmt.Sprintf("Background agent %s (%s) was cancelled", id, result.Type)
			}
			if msg != "" {
				app.executor.AddPendingNotification(msg)
				app.goalBackgroundCompleted("agent:"+id, msg)
			}
		}
	})
	// Account every invocation, not only background UI tasks. This also covers
	// synchronous task/coordinate calls, plan sub-agents, batches, and resumes.
	b.agentRunner.SetOnAgentUsage(func(_ string, result *agent.AgentResult) {
		app.accumulateScopedAgentResultUsage(result)
	})

	b.agentRunner.SetOnAgentProgress(func(id string, progress *agent.AgentProgress) {
		if app.hasProgram() {
			total := max(progress.TotalSteps, 1)
			app.safeSendToProgram(ui.BackgroundTaskProgressMsg{
				ID:            id,
				Progress:      float64(progress.CurrentStep) / float64(total),
				CurrentStep:   progress.CurrentStep,
				TotalSteps:    progress.TotalSteps,
				CurrentAction: progress.CurrentAction,
				ToolsUsed:     progress.ToolsUsed,
				Elapsed:       progress.Elapsed,
			})
		}
	})

	b.agentRunner.SetOnScratchpadUpdate(func(content string) {
		app.mu.Lock()
		app.scratchpad = content
		app.mu.Unlock()

		if app.session != nil {
			app.session.SetScratchpad(content)
		}

		if app.hasProgram() {
			app.safeSendToProgram(ui.ScratchpadMsg(content))
		}
	})

	// Wire thinking callback for sub-agents
	b.agentRunner.SetOnThinking(func(text string) {
		if app.hasProgram() {
			app.safeSendToProgram(ui.StreamThinkingMsg(text))
		}
	})

	// Wire sub-agent activity to UI. `prompt` is only set on the "start"
	// status — it becomes the feed's description for the agent entry.
	// Unified sink: journals sub-agent tool events (with agent_id) and
	// forwards to the active presenter — see agent_events.go.
	b.agentRunner.SetOnSubAgentActivity(app.handleSubAgentActivity)

	// Wire shell task completion notifications for model awareness
	b.taskManager.SetCompletionHandler(func(task *tasks.Task) {
		info := task.GetInfo()
		var msg string
		evidence := info.Summary
		if evidence == "" {
			evidence = info.Output
			if runes := []rune(evidence); len(runes) > 500 {
				evidence = string(runes[:250]) + "... [middle omitted] ..." + string(runes[len(runes)-250:])
			}
		}
		if info.Status == "completed" {
			msg = fmt.Sprintf("Background shell task %s completed (exit %d). Evidence: %s",
				info.ID, info.ExitCode, evidence)
		} else if info.Status == "failed" {
			msg = fmt.Sprintf("Background shell task %s failed (exit %d). Evidence: %s",
				info.ID, info.ExitCode, evidence)
		} else if info.Status == "cancelled" {
			msg = fmt.Sprintf("Background shell task %s was cancelled. Evidence: %s", info.ID, evidence)
		}
		if msg != "" {
			app.executor.AddPendingNotification(msg)
			app.goalBackgroundCompleted("shell:"+info.ID, msg)
		}
	})

	// Set up apply code block callback
	b.tuiModel.SetApplyCodeBlockCallback(app.handleApplyCodeBlock)

	// Set up permission callback
	b.permManager.SetPromptHandler(app.promptPermission)

	// Wire the out-of-workspace access gate (Claude-Code-style ask-on-access):
	// the executor pre-checks absolute paths against the workspace+granted dirs
	// and prompts the user to grant access to anything outside.
	if b.executor != nil {
		b.executor.SetDirAccessChecker(app.isDirAccessAllowed)
		b.executor.SetDirGrantHandler(app.dirGrantPrompt)
		// Discuss-mode action gate (foreground "don't implement during analysis").
		// discussGate reports analysis-and-unconfirmed; actionConfirmPrompt asks
		// once before the first mutation. Both no-op in headless (program == nil).
		b.executor.SetDiscussGate(app.discussGate)
		b.executor.SetActionConfirmHandler(app.actionConfirmPrompt)
	}

	// Set up ask_user tool
	if askUserTool, ok := b.registry.Get("ask_user"); ok {
		if aut, ok := askUserTool.(*tools.AskUserTool); ok {
			aut.SetHandler(app.promptQuestion)
		}
	}

	// Set up plan approval
	b.planManager.SetApprovalHandler(app.promptPlanApproval)
	b.planManager.SetApprovalCommitHandler(app.disablePlanModeAfterApproval)
	b.planManager.SetLintHandler(app.lintPlanBeforeApproval)

	// Set up plan progress updates
	b.planManager.SetProgressUpdateHandler(app.handlePlanProgressUpdate)

	// Set up diff preview (skip if permissions are disabled — no approval needed)
	if b.cfg.DiffPreview.Enabled && b.cfg.Permission.Enabled {
		diffAdapter := &diffHandlerAdapter{app: app}
		if writeTool, ok := b.registry.Get("write"); ok {
			if wt, ok := writeTool.(*tools.WriteTool); ok {
				wt.SetDiffHandler(diffAdapter)
				wt.SetDiffEnabled(true)
			}
		}
		if editTool, ok := b.registry.Get("edit"); ok {
			if et, ok := editTool.(*tools.EditTool); ok {
				et.SetDiffHandler(diffAdapter)
				et.SetDiffEnabled(true)
			}
		}
		if b.agentRunner != nil {
			b.agentRunner.SetWorkspaceReviewHandler(app.reviewWorkspaceChanges)
		}
	}

	// === PHASE 5: Wire UIBroadcaster to Coordinator ===
	if b.coordinator != nil {
		broadcaster := &uiBroadcasterAdapter{app: app}
		b.coordinator.SetUIBroadcaster(broadcaster)

		// Wire coordinator task callbacks to push agent tree snapshots to TUI
		b.coordinator.SetCallbacks(
			func(task *agent.CoordinatedTask) {
				// On task start — rebuild tree snapshot
				app.sendAgentTreeUpdate()
			},
			func(task *agent.CoordinatedTask, result *agent.AgentResult) {
				// On task complete — rebuild tree snapshot
				app.sendAgentTreeUpdate()
			},
			nil, // onAllComplete not needed for UI
		)

		logging.Debug("coordinator UI broadcaster wired")
	}

	// Wire the coordinate tool's coordinator factory HERE (not in
	// initIntegrations) so each per-call coordinator's callbacks can reach the
	// App. These fresh coordinators are the ONLY ones that ever hold tasks —
	// without this wiring the Agent Tree panel never received a single update
	// in production (round 9, agent-tree-dead-coordinator). Keep exactly ONE
	// SetCoordinatorFactory call site so the wiring can't drift.
	if coordTool, ok := b.registry.Get("coordinate"); ok {
		if ct, ok := coordTool.(*tools.CoordinateTool); ok {
			runner := b.agentRunner
			appCtx := b.ctx
			ct.SetCoordinatorFactory(func() any {
				coordConfig := &agent.CoordinatorConfig{MaxParallel: 3}
				coord := agent.NewCoordinator(appCtx, runner, coordConfig)
				coord.SetCallbacks(
					func(*agent.CoordinatedTask) { app.sendAgentTreeUpdateFrom(coord) },
					func(*agent.CoordinatedTask, *agent.AgentResult) { app.sendAgentTreeUpdateFrom(coord) },
					nil,
				)
				return &coordinatorToolAdapter{coord: coord}
			})
			logging.Debug("coordinate tool wired (agent-tree callbacks attached)")
		}
	}

	// Wire MetaAgent intervention callback to TUI toast
	if b.metaAgent != nil {
		b.metaAgent.SetInterventionCallback(func(agentID, reason, action, message string) {
			// Inject the steering text into the stuck agent so the model
			// actually acts on it — not just a UI toast (the old behavior threw
			// the computed advice away).
			if b.agentRunner != nil && message != "" {
				b.agentRunner.InjectSteer(agentID, message)
			}
			msg := fmt.Sprintf("⚡ Meta-Agent: %s → %s", action, reason)
			app.safeSendToProgram(ui.LearningInsightMsg{Message: msg})
		})
	}

	// Wire Agent Runner onThinking callback to TUI
	if b.agentRunner != nil {
		b.agentRunner.SetOnThinking(func(text string) {
			if app.hasProgram() {
				app.safeSendToProgram(ui.StreamThinkingMsg(text))
			}
		})
	}

	return nil
}

// dispatchMCPToolsChanged is invoked by the MCP manager whenever a server's
// tool list is refreshed (either via explicit /mcp refresh or a server-sent
// tools/list_changed notification). It runs concurrently with the main
// build path: during startup it may fire before the App is ready.
//
// If the App is ready, we reconcile the registry and emit a UI toast. If
// not, we queue the server name; wireDependencies drains the queue once
// assembleApp has run.
func (b *Builder) dispatchMCPToolsChanged(name string) {
	b.mcpDispatchMu.Lock()
	app := b.mcpDispatchApp
	if app == nil {
		b.mcpPendingToolsChanged = append(b.mcpPendingToolsChanged, name)
		b.mcpDispatchMu.Unlock()
		return
	}
	b.mcpDispatchMu.Unlock()

	// SyncMCPToolsForServer + UI notification outside the lock so a slow
	// LLM client SetTools call can't stall concurrent dispatches from
	// other servers.
	app.SyncMCPToolsForServer(name)
	app.safeSendToProgram(ui.StatusUpdateMsg{
		Type:    ui.StatusStreamResume,
		Message: fmt.Sprintf("MCP %q: tool list updated", name),
	})
}

// assembleApp creates the final App instance from built components.
func (b *Builder) assembleApp() *App {
	// Return cached instance if already created
	if b.cachedApp != nil {
		return b.cachedApp
	}

	b.cachedApp = &App{
		config:                        b.cfg,
		workDir:                       b.workDir,
		client:                        b.mainClient,
		registry:                      b.registry,
		executor:                      b.executor,
		bashSandbox:                   b.bashSandbox,
		restoreActiveWorktree:         b.restoreActiveWorktree,
		session:                       b.session,
		tui:                           b.tuiModel,
		ctx:                           b.ctx,
		cancel:                        b.cancel, // Use the saved cancel function
		projectInfo:                   b.projectInfo,
		contextManager:                b.contextManager,
		promptBuilder:                 b.promptBuilder,
		contextAgent:                  b.contextAgent,
		permManager:                   b.permManager,
		permPending:                   make(map[string]chan permission.Decision),
		questionPending:               make(map[string]chan string),
		diffResponseChan:              make(chan ui.DiffDecision, 1),
		multiDiffResponseChan:         make(chan map[string]ui.DiffDecision, 1),
		diffPending:                   make(map[string]chan ui.DiffDecision),
		multiDiffPending:              make(map[string]chan map[string]ui.DiffDecision),
		planManager:                   b.planManager,
		planPending:                   make(map[string]chan planApprovalResponse),
		hooksManager:                  b.hooksManager,
		taskManager:                   b.taskManager,
		undoManager:                   b.undoManager,
		agentRunner:                   b.agentRunner,
		commandHandler:                b.commandHandler,
		sessionManager:                b.sessionManager,
		searchCache:                   b.searchCache,
		rateLimiter:                   b.rateLimiter,
		auditLogger:                   b.auditLogger,
		toolUsage:                     toolusage.NewLedger(filepath.Join(b.configDir, "tool_usage.json")),
		fileWatcher:                   b.fileWatcher,
		codeIntelProvider:             b.codeIntelProvider,
		lspManager:                    b.lspManager,
		replManager:                   b.replManager,
		harnessStore:                  b.harnessStore,
		deferredHybrid:                b.deferredHybrid,
		runtimeREPLCapabilityDisabled: b.replCapabilityDisabled,
		taskRouter:                    b.taskRouter,
		orchestrator:                  b.taskOrchestrator,
		reliability:                   NewReliabilityManager(),
		policy:                        NewPolicyEngine(),
		phaseMetrics:                  NewPhaseMetrics(),
		toolMetrics:                   NewToolMetrics(),
		// Phase 5: Agent System Improvements
		coordinator:       b.coordinator,
		agentTypeRegistry: b.agentTypeRegistry,
		strategyOptimizer: b.strategyOptimizer,
		metaAgent:         b.metaAgent,
		// Phase 6: Tree Planner
		treePlanner:         b.treePlanner,
		planningModeEnabled: b.cfg.Plan.Enabled,
		// MCP (Model Context Protocol)
		mcpManager:           b.mcpManager,
		mcpInitialSummary:    strings.TrimSpace(b.pluginStartupSummary + "\n" + b.mcpConnectSummary),
		pluginAutoUpdater:    b.pluginAutoUpdater,
		pluginCommandUpdater: b.pluginCommandUpdater,
		// Loops (autonomous recurring tasks). Wired here so the App
		// has access from start; the background scheduler is started
		// later by App.Run.
		loopManager:   b.loopManager,
		loopMemory:    b.loopMemory,
		sessionMemory: b.sessionMemory,
		workingMemory: b.workingMemory,
		// Persistent stores for flush on shutdown
		memoryStore:  b.memStore,
		errorStore:   b.errorStore,
		exampleStore: b.exampleStore,
		// Auto retry tracking
		rateLimitRetryCount: make(map[string]int),
		autoResumeCount:     make(map[string]int),
		// Step rollback snapshots
		stepRollbackSnapshots: make(map[string]*stepRollbackSnapshot),
	}
	if b.hooksManager != nil {
		b.hooksManager.SetMCPHookInvoker(b.cachedApp.invokeMCPHook)
	}
	b.cachedApp.runtimeEngineMode.Store(encodeRuntimeEngineMode(b.cfg.Engine.Mode))
	b.cachedApp.memoryAutoInject.Store(
		b.memStore != nil && b.cfg.Memory.Enabled && b.cfg.Memory.AutoInject,
	)
	b.cachedApp.memoryAllowGlobal.Store(
		b.memStore != nil && b.cfg.Memory.Enabled && b.cfg.Memory.AllowGlobal,
	)

	// Wire rate limit callback from runner to app's limiter
	if b.agentRunner != nil && b.rateLimiter != nil {
		b.agentRunner.SetRateLimitCallback(func(rl *client.RateLimitMetadata) {
			b.cachedApp.handleRateLimitMetadata(rl)
		})
	}

	if !b.cfg.Bare {
		journalDir := ""
		if key := b.options.WorktreeRuntimeKey; key != "" && b.configDirErr == nil {
			identity := sha256.Sum256([]byte(key))
			journalDir = filepath.Join(b.configDir, "worktree-runtime", fmt.Sprintf("%x", identity))
		}
		j, err := newExecutionJournalForWorkDir(b.workDir, journalDir)
		if err == nil {
			b.cachedApp.journal = j
		} else {
			logging.Warn("failed to initialize execution journal", "error", err)
		}
	}

	// Wire up user input callback for agents
	if b.agentRunner != nil {
		b.agentRunner.SetOnInput(func(prompt string) (string, error) {
			return b.cachedApp.promptQuestion(b.ctx, prompt, nil, "")
		})
	}

	// Wire per-tool phase observer → app-level metrics collectors. Tool
	// timing feeds both the raw PhaseMetrics buffer (p50/p95 aggregate for
	// PhaseTool) and the ToolMetrics collector (per-tool counts + error
	// classifier). Kept inside builder so internal/tools doesn't import
	// internal/app.
	if b.executor != nil && b.cachedApp != nil {
		app := b.cachedApp
		b.executor.SetPhaseObserver(func(tool string, d time.Duration, success bool) {
			app.recordToolPhaseOutcome(tool, d, success)
		})
		b.executor.SetToolWaitBudgetResolver(func(tool string, _ map[string]any) (time.Duration, bool) {
			if tool == "ask_user" {
				return app.questionPromptTimeout(), true
			}
			return 0, false
		})
		// Adaptive parallelism: executor consults ToolMetrics to decide
		// whether a group of reads should run serialized (when any tool
		// in the group has low success rate).
		if app.toolMetrics != nil {
			b.executor.SetToolStatsLookup(app.toolMetrics.Lookup)
		}
	}

	if b.contextManager != nil {
		b.contextManager.SetCompactionCommitter(b.cachedApp.commitRewindCompaction)
		b.contextManager.SetCompactionHooks(appcontext.CompactionHooks{Before: b.cachedApp.prepareCompactionHooks, After: b.cachedApp.completeCompactionHooks})
	}
	if b.session != nil && b.sessionManager.PersistenceEnabled() {
		b.session.SetHistoryWindowHandler(b.cachedApp.flushHistoryWindowArchives)
	}
	return b.cachedApp
}

// addError records a non-fatal error during build.
func (b *Builder) addError(err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buildErrors = append(b.buildErrors, err)
}

// finalizeError combines all build errors into a single error.
func (b *Builder) finalizeError() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.buildErrors) == 0 {
		return nil
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "app build failed with %d error(s)", len(b.buildErrors))
	for i, err := range b.buildErrors {
		fmt.Fprintf(&sb, "\n  %d. %s", i+1, err.Error())
	}
	return fmt.Errorf("%s", sb.String())
}

// ========== UIBroadcaster Adapter (Phase 5) ==========

// uiBroadcasterAdapter implements agent.UIBroadcaster for tea.Program.
type uiBroadcasterAdapter struct {
	app *App
}

// BroadcastTaskStarted sends a task started event to the UI.
func (a *uiBroadcasterAdapter) BroadcastTaskStarted(taskID, message, planType string) {
	if a.app != nil && a.app.hasProgram() {
		a.app.safeSendToProgram(ui.TaskStartedEvent{
			TaskID:   taskID,
			Message:  message,
			PlanType: planType,
		})
	}
}

// BroadcastTaskCompleted sends a task completed event to the UI.
func (a *uiBroadcasterAdapter) BroadcastTaskCompleted(taskID string, success bool, duration time.Duration, err error, planType string) {
	if a.app != nil && a.app.hasProgram() {
		a.app.safeSendToProgram(ui.TaskCompletedEvent{
			TaskID:   taskID,
			Success:  success,
			Duration: duration,
			Error:    err,
			PlanType: planType,
		})
	}
}

// BroadcastTaskProgress sends a task progress event to the UI.
func (a *uiBroadcasterAdapter) BroadcastTaskProgress(taskID string, progress float64, message string) {
	if a.app != nil && a.app.hasProgram() {
		a.app.safeSendToProgram(ui.TaskProgressEvent{
			TaskID:   taskID,
			Progress: progress,
			Message:  message,
		})
	}
}

// ========== Phase 2: Example Store Adapter ==========

// exampleStoreAdapter adapts memory.ExampleStore to agent.ExampleStoreInterface.
type exampleStoreAdapter struct {
	store *memory.ExampleStore
}

func (a *exampleStoreAdapter) LearnFromSuccess(taskType, prompt, agentType, output string, duration time.Duration, tokens int) error {
	return a.store.LearnFromSuccess(taskType, prompt, agentType, output, duration, tokens)
}

func (a *exampleStoreAdapter) GetSimilarExamples(prompt string, limit int) []agent.TaskExampleSummary {
	examples := a.store.GetSimilarExamples(prompt, limit)
	result := make([]agent.TaskExampleSummary, len(examples))
	for i, ex := range examples {
		result[i] = agent.TaskExampleSummary{
			ID:          ex.ID,
			TaskType:    ex.TaskType,
			InputPrompt: ex.InputPrompt,
			AgentType:   ex.AgentType,
			Duration:    ex.Duration,
			Score:       ex.Score,
		}
	}
	return result
}

func (a *exampleStoreAdapter) GetExamplesForContext(taskType, prompt string, limit int) string {
	return a.store.GetExamplesForContext(taskType, prompt, limit)
}

// routerExampleStoreAdapter adapts memory.ExampleStore to router.ExampleStoreInterface.
type routerExampleStoreAdapter struct {
	store *memory.ExampleStore
}

func (a *routerExampleStoreAdapter) GetSimilarExamples(prompt string, limit int) []router.ExampleSummary {
	examples := a.store.GetSimilarExamples(prompt, limit)
	result := make([]router.ExampleSummary, len(examples))
	for i, ex := range examples {
		result[i] = router.ExampleSummary{
			ID:          ex.ID,
			TaskType:    ex.TaskType,
			InputPrompt: ex.InputPrompt,
			AgentType:   ex.AgentType,
			Duration:    ex.Duration,
			Score:       ex.Score,
		}
	}
	return result
}

func (a *routerExampleStoreAdapter) GetExamplesForContext(taskType, prompt string, limit int) string {
	return a.store.GetExamplesForContext(taskType, prompt, limit)
}

func (a *routerExampleStoreAdapter) LearnFromSuccess(taskType, prompt, agentType, output string, duration time.Duration, tokens int) error {
	return a.store.LearnFromSuccess(taskType, prompt, agentType, output, duration, tokens)
}

// ========== Phase 2: Shared Memory Tool Adapter ==========

// sharedMemoryToolAdapter adapts agent.SharedMemory to tools.SharedMemoryInterface.
type sharedMemoryToolAdapter struct {
	memory *agent.SharedMemory
}

func (a *sharedMemoryToolAdapter) Write(key string, value any, entryType string, sourceAgent string) {
	a.memory.Write(key, value, agent.SharedEntryType(entryType), sourceAgent)
}

func (a *sharedMemoryToolAdapter) WriteWithTTL(key string, value any, entryType string, sourceAgent string, ttl time.Duration) {
	a.memory.WriteWithTTL(key, value, agent.SharedEntryType(entryType), sourceAgent, ttl)
}

func (a *sharedMemoryToolAdapter) Read(key string) (tools.SharedMemoryEntry, bool) {
	entry, ok := a.memory.Read(key)
	if !ok {
		return tools.SharedMemoryEntry{}, false
	}
	return tools.SharedMemoryEntry{
		Key:       entry.Key,
		Value:     entry.Value,
		Type:      string(entry.Type),
		Source:    entry.Source,
		Timestamp: entry.Timestamp,
		Version:   entry.Version,
	}, true
}

func (a *sharedMemoryToolAdapter) ReadByType(entryType string) []tools.SharedMemoryEntry {
	entries := a.memory.ReadByType(agent.SharedEntryType(entryType))
	result := make([]tools.SharedMemoryEntry, len(entries))
	for i, entry := range entries {
		result[i] = tools.SharedMemoryEntry{
			Key:       entry.Key,
			Value:     entry.Value,
			Type:      string(entry.Type),
			Source:    entry.Source,
			Timestamp: entry.Timestamp,
			Version:   entry.Version,
		}
	}
	return result
}

func (a *sharedMemoryToolAdapter) ReadAll() []tools.SharedMemoryEntry {
	entries := a.memory.ReadAll()
	result := make([]tools.SharedMemoryEntry, len(entries))
	for i, entry := range entries {
		result[i] = tools.SharedMemoryEntry{
			Key:       entry.Key,
			Value:     entry.Value,
			Type:      string(entry.Type),
			Source:    entry.Source,
			Timestamp: entry.Timestamp,
			Version:   entry.Version,
		}
	}
	return result
}

func (a *sharedMemoryToolAdapter) Delete(key string) bool {
	return a.memory.Delete(key)
}

func (a *sharedMemoryToolAdapter) GetForContext(agentID string, maxEntries int) string {
	return a.memory.GetForContext(agentID, maxEntries)
}

// ========== Context Predictor Adapter ==========

// automaticReader reads previews under the same grants and Read rules as a read
// call, except that nothing is asked: a file that would need approval is skipped.
func (b *Builder) automaticReader() *tools.AutomaticReader {
	readTool, _ := b.registry.Get("read")
	var grants func() []string
	if rt, ok := readTool.(*tools.ReadTool); ok {
		grants = rt.AllowedDirs
	}
	return tools.NewAutomaticReader(b.workDir, grants, func(path string) bool {
		return b.permManager == nil || b.permManager.AllowsDirectHostRead(b.ctx, b.workDir, path)
	})
}

// contextPredictorAdapter adapts appcontext.ContextPredictor to agent.PredictorInterface.
type contextPredictorAdapter struct {
	predictor *appcontext.ContextPredictor
}

func (a *contextPredictorAdapter) PredictFiles(currentFile string, limit int) []agent.PredictedFile {
	predictions := a.predictor.PredictFiles(currentFile, limit)
	result := make([]agent.PredictedFile, len(predictions))
	for i, p := range predictions {
		result[i] = agent.PredictedFile{
			Path:       p.Path,
			Confidence: p.Confidence,
			Reason:     p.Reason,
		}
	}
	return result
}

// contextPredictorToolsAdapter adapts appcontext.ContextPredictor to tools.FilePredictor.
type contextPredictorToolsAdapter struct {
	predictor *appcontext.ContextPredictor
}

func (a *contextPredictorToolsAdapter) PredictFiles(currentFile string, limit int) []tools.PredictedFile {
	predictions := a.predictor.PredictFiles(currentFile, limit)
	result := make([]tools.PredictedFile, len(predictions))
	for i, p := range predictions {
		result[i] = tools.PredictedFile{
			Path:       p.Path,
			Confidence: p.Confidence,
			Reason:     p.Reason,
		}
	}
	return result
}

// errorLearnerAdapter adapts *memory.ErrorStore to tools.ErrorLearner.
type errorLearnerAdapter struct {
	store *memory.ErrorStore
}

func (a *errorLearnerAdapter) LearnError(errorType, pattern, solution string, tags []string) error {
	return a.store.LearnError(errorType, pattern, solution, tags)
}

// ========== Coordinator Tool Adapter ==========

// coordinatorToolAdapter wraps *agent.Coordinator to match the coordinate tool's interface.
type coordinatorToolAdapter struct {
	coord *agent.Coordinator
}

func (a *coordinatorToolAdapter) AddTask(prompt string, agentType any, priority any, deps []string) string {
	at := agent.ParseAgentType(fmt.Sprintf("%v", agentType))
	p := agent.TaskPriority(5)
	switch v := priority.(type) {
	case int:
		p = agent.TaskPriority(v)
	case float64:
		p = agent.TaskPriority(int(v))
	}
	return a.coord.AddTask(prompt, at, p, deps)
}

func (a *coordinatorToolAdapter) Start() {
	a.coord.Start()
}

func (a *coordinatorToolAdapter) SetMaxParallel(maxParallel int) {
	a.coord.SetMaxParallel(maxParallel)
}

// Stop tears down the coordinator (cancels its context, ending processLoop).
// CoordinateTool.Execute defers this so a per-call coordinator built from the
// app-lifetime context doesn't leak a context node on every coordinate call.
func (a *coordinatorToolAdapter) Stop() {
	a.coord.Stop()
}

// CancelRunning forwards to Coordinator.CancelRunning — the coordinate tool
// calls it on teardown so Esc/timeout actually stops the spawned agents.
func (a *coordinatorToolAdapter) CancelRunning() int {
	return a.coord.CancelRunning()
}

func (a *coordinatorToolAdapter) CancelRunningAndWait(ctx context.Context) int {
	return a.coord.CancelRunningAndWait(ctx)
}

func (a *coordinatorToolAdapter) WaitWithTimeout(ctx context.Context, timeout time.Duration) (map[string]any, error) {
	// Coordinator.WaitWithTimeout returns a partial results snapshot ALONGSIDE
	// a timeout/cancellation error now — whatever sub-tasks finished before
	// the deadline. Convert and pass it through instead of discarding it on
	// any non-nil err; CoordinateTool.Execute renders it with a note about
	// which tasks didn't finish rather than losing completed work to a bare
	// error.
	results, err := a.coord.WaitWithTimeoutCtx(ctx, timeout)
	out := make(map[string]any, len(results))
	for k, v := range results {
		out[k] = v
	}
	return out, err
}

func (a *coordinatorToolAdapter) GetStatus() any {
	return a.coord.GetStatus()
}
