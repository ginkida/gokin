package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"gokin/internal/agent"
	"gokin/internal/app"
	"gokin/internal/chat"
	"gokin/internal/claudesources"
	"gokin/internal/config"
	appcontext "gokin/internal/context"
	"gokin/internal/gitexec"
	"gokin/internal/goals"
	"gokin/internal/hooks"
	"gokin/internal/lifecycle"
	"gokin/internal/logging"
	"gokin/internal/permission"
	"gokin/internal/plugins"
	"gokin/internal/security"
	"gokin/internal/setup"
	"gokin/internal/tools"

	"github.com/google/uuid"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

var (
	// version is the dev-time fallback. Release builds inject the real value
	// via `-X main.version=$(git describe --tags)` — see .github/workflows/release.yml.
	// Bump this when merging a sprint worth of changes so `go build` without
	// ldflags still shows something sensible in /version.
	version                = "0.105.0"
	cfgFile                string
	model                  string
	reasoningEffort        string
	sdkThinkingMode        string
	sdkThinkingTokens      int32
	sdkThinkingDisplay     string
	contextWindow          int
	provider               string
	baseURL                string
	runSetup               bool
	continueLast           bool
	resumeSession          string
	resetSessionPolicy     bool
	sessionID              string
	forkSession            bool
	backgroundMode         bool
	launchWorktreeName     string
	noSessionPersistence   bool
	headless               bool
	deferredSchemas        bool
	printMode              bool
	verbose                bool
	includePartialMessages bool
	forwardSubagentText    bool
	permissionPromptTool   string
	awaitSDKInitialize     bool
	sdkInitializeFieldList string
	sdkMCPConfigSources    []string
	prompt                 string
	outputFormat           string
	inputFormat            string
	headlessTurns          int
	headlessLimit          time.Duration
	headlessBudget         float64
	permissionMode         string
	skipPermissions        bool
	allowSDKBypass         bool
	allowNetwork           bool
	requireSandbox         bool
	noSandbox              bool
	toolCeiling            []string
	allowedTools           []string
	deniedTools            []string
	allowedToolsCompat     []string
	deniedToolsCompat      []string
	addDirs                []string
	pluginDirs             []string
	claudeAgentSource      string
	claudeMainAgent        string
	claudeSettingSources   string
	claudeFlagSettings     string
	systemPrompt           string
	systemPromptFile       string
	appendSystemPrompt     string
	appendSystemFile       string
	jsonSchema             string
	bare                   bool
	noPlugins              bool
	strictPermissions      bool
	brief                  bool
	noSelfReview           bool
	debugCategories        string
	debugFile              string
	rootInvocationArgs     []string
)

const maxHeadlessStdinBytes = 16 << 20

var headlessStdinFirstByteTimeout = 3 * time.Second

// rootLongHelp is the first thing a new user reads, and it names the default
// provider — which is to say it tells them which API key to go and obtain. It
// is a const rather than an inline literal so a test can hold it against
// config.DefaultConfig: the claim went stale once already, still naming DeepSeek
// after the default moved to GLM.
const rootLongHelp = `Gokin is a CLI tool for AI-assisted coding. Supports GLM
(default), DeepSeek, Kimi Code, and Ollama. It provides an
interactive chat interface with tools for reading, writing, and
editing files, running commands, and orchestrating multi-agent
workflows — with zero proxies between you and the provider you
choose.

To read code and run checks while blocking file-edit tools:
  gokin -p --permission-mode default --tools read,glob,grep,list_dir,tree,bash,run_tests,verify_code --allowed-tools bash,run_tests,verify_code "Run tests and analyze failures"
Shell commands can still write files. Elevated bash commands still require
approval and are denied in headless mode.

Redirected text input waits up to 3s for the first stdin byte, then proceeds
without stdin if none arrives. Once input starts, it reads to EOF (16 MiB limit)
without a total deadline. Use < /dev/null to skip stdin immediately.
--input-format stream-json waits for protocol messages without this bound.`

func newRootCommand() *cobra.Command {
	rootCmd := &cobra.Command{
		Use:          "gokin",
		Short:        "AI-powered CLI assistant for code",
		Long:         rootLongHelp,
		Args:         cobra.ArbitraryArgs,
		RunE:         runApp,
		SilenceUsage: true,
		Version:      version,
	}

	// Global flags
	rootCmd.PersistentFlags().StringVar(&permissionPromptTool, "permission-prompt-tool", "", "SDK permission transport (stdio only)")
	rootCmd.PersistentFlags().BoolVar(&includePartialMessages, "include-partial-messages", false, "include model stream events in SDK stream-json output")
	rootCmd.PersistentFlags().BoolVar(&forwardSubagentText, "forward-subagent-text", false, "include foreground subagent text and thinking in SDK stream-json output")
	rootCmd.PersistentFlags().BoolVar(&verbose, "verbose", false, "emit Claude Agent SDK text envelopes with stream-json output")
	rootCmd.PersistentFlags().BoolVar(&awaitSDKInitialize, "await-initialize", false, "require an initial SDK control request on stdin")
	rootCmd.PersistentFlags().StringVar(&sdkInitializeFieldList, "initialize-fields", "", "read settings and/or disallowedTools from the first SDK initialize request")
	rootCmd.PersistentFlags().StringArrayVar(&sdkMCPConfigSources, "mcp-config", nil, "load SDK MCP servers from a JSON document or file")
	rootCmd.PersistentFlags().StringVar(&cfgFile, "config", "", "config file (default is $HOME/.config/gokin/config.yaml)")
	rootCmd.PersistentFlags().StringVar(&model, "model", "", "model ID for this run (see gokin models)")
	rootCmd.PersistentFlags().IntVar(&contextWindow, "context-window", 0, "context limit for this run in tokens. With models use, save for this model (0 to reset)")
	rootCmd.PersistentFlags().StringVar(&reasoningEffort, "effort", "", "reasoning effort for GLM-5.3/5.4 or Kimi K3: auto, low, high, or max")
	rootCmd.PersistentFlags().StringVar(&sdkThinkingMode, "thinking", "", "SDK launch thinking mode: adaptive or disabled")
	rootCmd.PersistentFlags().Int32Var(&sdkThinkingTokens, "max-thinking-tokens", 0, "SDK launch thinking budget")
	rootCmd.PersistentFlags().StringVar(&sdkThinkingDisplay, "thinking-display", "", "SDK thinking display mode (omitted)")
	rootCmd.PersistentFlags().StringVar(&provider, "provider", "", "provider to use for this run ("+strings.Join(config.ProviderNames(), ", ")+")")
	rootCmd.PersistentFlags().StringVar(&baseURL, "base-url", "", "custom provider API base URL for this run (in-memory only)")
	rootCmd.PersistentFlags().BoolVar(&runSetup, "setup", false, "run the setup wizard")
	rootCmd.PersistentFlags().BoolVarP(&continueLast, "continue", "c", false, "continue the most recent session in this workspace")
	rootCmd.PersistentFlags().StringVarP(&resumeSession, "resume", "r", "", "resume an exact session ID or saved title in the current workspace")
	rootCmd.PersistentFlags().StringVar(&sessionID, "session-id", "", "use a specific UUID for a new session")
	rootCmd.PersistentFlags().BoolVar(&forkSession, "fork-session", false, "resume into a new session ID instead of modifying the source")
	rootCmd.PersistentFlags().BoolVar(&backgroundMode, "background", false, "start as a detached session and return immediately")
	rootCmd.PersistentFlags().BoolVar(&backgroundMode, "bg", false, "start as a detached session and return immediately")
	rootCmd.PersistentFlags().BoolVar(&noSessionPersistence, "no-session-persistence", false, "do not save or auto-load session state for this process")
	rootCmd.PersistentFlags().BoolVar(&deferredSchemas, "deferred-schemas", true, "publish compact tool schemas with tool_search/use_tool (--deferred-schemas=false publishes every schema)")
	rootCmd.PersistentFlags().BoolVar(&headless, "headless", false, "run one prompt without the interactive TUI")
	rootCmd.PersistentFlags().BoolVarP(&printMode, "print", "p", false, "run one prompt and exit (alias for --headless)")
	rootCmd.PersistentFlags().StringVar(&prompt, "prompt", "", "prompt to run initially (headless also accepts redirected stdin)")
	rootCmd.PersistentFlags().StringVar(&outputFormat, "output-format", "text", "headless output format: text, json, or stream-json")
	rootCmd.PersistentFlags().StringVar(&inputFormat, "input-format", "text", "headless input format: text or stream-json")
	rootCmd.PersistentFlags().IntVar(&headlessTurns, "max-turns", 0, "maximum model/tool rounds in headless mode (0 means no turn cap)")
	rootCmd.PersistentFlags().DurationVar(&headlessLimit, "timeout", 0, "overall headless execution deadline, for example 30m (0 disables)")
	rootCmd.PersistentFlags().Float64Var(&headlessBudget, "max-budget-usd", 0, "maximum estimated provider cost in headless mode (0 disables)")
	rootCmd.PersistentFlags().StringVar(&permissionMode, "permission-mode", "", "permission mode for this run: default, acceptEdits, dontAsk, bypassPermissions, or plan")
	rootCmd.PersistentFlags().BoolVar(&resetSessionPolicy, "reset-session-policy", false, "discard saved session limits and use only this invocation's policy flags")
	rootCmd.PersistentFlags().BoolVar(&skipPermissions, "dangerously-skip-permissions", false, "bypass permission prompts for this run (sandbox, path boundaries, and hard safety checks remain active)")
	rootCmd.PersistentFlags().BoolVar(&allowSDKBypass, "allow-dangerously-skip-permissions", false, "allow a local SDK host to request bypassPermissions during this run")
	rootCmd.PersistentFlags().BoolVar(&allowNetwork, "allow-network", false, "allow host network access for sandboxed commands in this run")
	rootCmd.PersistentFlags().BoolVar(&requireSandbox, "require-sandbox", false, "refuse command execution if OS sandbox enforcement is unavailable")
	rootCmd.PersistentFlags().BoolVar(&noSandbox, "no-sandbox", false, "explicitly disable command isolation for this run")
	rootCmd.PersistentFlags().StringSliceVar(&allowedToolsCompat, "allowedTools", nil, "pre-approve matching tools for this run without widening --tools (Claude-compatible)")
	rootCmd.PersistentFlags().StringSliceVar(&allowedTools, "allowed-tools", nil, "pre-approve matching tools for this run without widening --tools (see command-analysis example above)")
	rootCmd.PersistentFlags().StringSliceVar(&toolCeiling, "tools", nil, "restrict tools to exact names or presets: @read (local inspection + todo), @test (@read + bash/run_tests/verify_code), @edit (@test + edit/write/mkdir); comma-separated; empty means no tools")
	rootCmd.PersistentFlags().StringSliceVar(&deniedTools, "disallowed-tools", nil, "deny matching tools/calls; bare names are also hidden from the model")
	rootCmd.PersistentFlags().StringSliceVar(&deniedToolsCompat, "disallowedTools", nil, "deny matching tools/calls; bare names are also hidden from the model (Claude-compatible)")
	rootCmd.PersistentFlags().StringVar(&claudeMainAgent, "agent", "", "select a named agent for the main session")
	rootCmd.PersistentFlags().StringVar(&claudeAgentSource, "agents", "", "define subagents for this session as JSON (headless also accepts a JSON file)")
	rootCmd.PersistentFlags().StringVar(&claudeSettingSources, "setting-sources", "", "load selected Claude filesystem sources: user,project,local (default all; empty selects none)")
	rootCmd.PersistentFlags().StringVar(&claudeFlagSettings, "settings", "", "launch settings as inline JSON or a JSON file")
	rootCmd.PersistentFlags().StringArrayVar(&pluginDirs, "plugin-dir", nil, "load skills, agents, hooks, MCP, and LSP servers from a Claude plugin directory (repeatable; session only)")
	rootCmd.PersistentFlags().StringArrayVar(&addDirs, "add-dir", nil, "grant access to a directory outside the workspace (repeatable; in-memory for this run)")
	rootCmd.PersistentFlags().StringVar(&systemPrompt, "system-prompt", "", "replace the generated system prompt for this run")
	rootCmd.PersistentFlags().StringVar(&systemPromptFile, "system-prompt-file", "", "replace the generated system prompt from a UTF-8 file for this run")
	rootCmd.PersistentFlags().StringVar(&appendSystemPrompt, "append-system-prompt", "", "append instructions to the system prompt for this run")
	rootCmd.PersistentFlags().StringVar(&appendSystemFile, "append-system-prompt-file", "", "append instructions from a UTF-8 file for this run")
	rootCmd.PersistentFlags().StringVar(&jsonSchema, "json-schema", "", "validate the final headless result against an inline JSON Schema")
	rootCmd.PersistentFlags().BoolVar(&bare, "bare", false, "start a minimal Read/Edit/Bash runtime without auto-discovery (Claude-compatible)")
	rootCmd.PersistentFlags().BoolVar(&noPlugins, "no-plugins", false, "disable plugin discovery and components, preserving MCP, skills, hooks and settings (GOKIN_NO_PLUGINS=1)")
	rootCmd.PersistentFlags().BoolVar(&strictPermissions, "strict-permissions", false, "end headless execution with policy_blocked on the first permission denial")
	rootCmd.PersistentFlags().BoolVar(&brief, "brief", false, "request a single-line headless summary; text output also lists changed files")
	rootCmd.PersistentFlags().BoolVar(&noSelfReview, "no-self-review", false, "disable optional headless completion review and verification nudges; keep the hard done-gate (GOKIN_NO_SELF_REVIEW=1)")
	rootCmd.PersistentFlags().StringVar(&debugCategories, "debug", "", "enable file debug logging with optional categories, for example api,mcp")
	rootCmd.PersistentFlags().Lookup("debug").NoOptDefVal = "*"
	rootCmd.Flags().StringVarP(&launchWorktreeName, "worktree", "w", "", "start in a Git worktree with an optional name")
	rootCmd.PersistentFlags().StringVar(&debugFile, "debug-file", "", "write debug logs to this file (implicitly enables --debug)")

	// Version command
	rootCmd.AddCommand(&cobra.Command{
		Use:   "version",
		Short: "Print the version number",
		Run: func(cmd *cobra.Command, args []string) {
			fmt.Printf("gokin version %s\n", version)
		},
	})

	// Update command
	rootCmd.AddCommand(newUpdateCmd())
	rootCmd.AddCommand(newEvalCmd())
	rootCmd.AddCommand(newDoctorCmd())
	rootCmd.AddCommand(newMCPCmd())
	rootCmd.AddCommand(newSessionsCmd())
	rootCmd.AddCommand(newModelsCmd())
	_ = rootCmd.RegisterFlagCompletionFunc("provider", cobra.FixedCompletions(config.ProviderNames(), cobra.ShellCompDirectiveNoFileComp))
	_ = rootCmd.RegisterFlagCompletionFunc("model", completeModelIDs)
	_ = rootCmd.RegisterFlagCompletionFunc("effort", cobra.FixedCompletions([]string{"auto", "low", "high", "max"}, cobra.ShellCompDirectiveNoFileComp))
	rootCmd.AddCommand(plugins.NewCommand(func() (plugins.Options, error) {
		if bare {
			return plugins.Options{}, fmt.Errorf("plugin management is unavailable in bare mode")
		}
		work, err := os.Getwd()
		if err != nil {
			return plugins.Options{}, err
		}
		var cfg *config.Config
		if cfgFile != "" {
			cfg, err = config.LoadFrom(cfgFile)
		} else {
			cfg, err = config.LoadWithProjectDir(work)
		}
		if err != nil {
			return plugins.Options{}, err
		}
		return plugins.Options{WorkDir: work, Trusted: hooks.IsWorkspaceTrusted(work, cfg.Hooks.TrustedWorkspaces)}, nil
	}))
	rootCmd.AddCommand(newBackgroundAgentsCmd())
	rootCmd.AddCommand(newBackgroundLogsCmd())
	rootCmd.AddCommand(newBackgroundResultCmd())
	rootCmd.AddCommand(newBackgroundStopCmd())
	rootCmd.AddCommand(newBackgroundRemoveCmd())
	rootCmd.AddCommand(newBackgroundRespawnCmd())
	rootCmd.AddCommand(newBackgroundSendCmd())
	rootCmd.AddCommand(newBackgroundAttachCmd())

	return rootCmd
}

func main() {
	rootCmd := newRootCommand()
	rootInvocationArgs = normalizeWorktreeArgs(normalizeOptionalDebugArgs(os.Args[1:]))
	rootCmd.SetArgs(rootInvocationArgs)
	if err := rootCmd.Execute(); err != nil {
		os.Exit(commandExitCode(err))
	}
}

func runApp(cmd *cobra.Command, args []string) (runErr error) {
	var trace *lifecycle.Trace
	if headless || printMode || os.Getenv(backgroundJobEnv) != "" {
		trace = lifecycle.New(os.Stderr)
		defer trace.Finish()
	}
	backgroundWorker, err := beginBackgroundWorker(trace)
	if err != nil {
		return err
	}
	if backgroundWorker != nil {
		defer func() { backgroundWorker.finish(runErr) }()
		stopSignals := backgroundWorker.installSignalContext(cmd)
		defer stopSignals()
	}
	if backgroundMode {
		if backgroundWorker != nil {
			return fmt.Errorf("background worker invocation retained --background")
		}
		return launchBackgroundSession(cmd, args)
	}

	effectiveHeadless := headless || printMode || (verbose && inputFormat == "stream-json" && outputFormat == "stream-json")
	if permissionPromptTool != "" && (permissionPromptTool != "stdio" || !verbose || inputFormat != "stream-json" || outputFormat != "stream-json") {
		return fmt.Errorf("--permission-prompt-tool supports only stdio with --verbose and stream-json input/output")
	}
	trace.Phase("cli_validation")
	if !effectiveHeadless && (brief || strictPermissions || noSelfReview) {
		return fmt.Errorf("--brief, --strict-permissions and --no-self-review require --headless or --print")
	}
	headlessFormat, err := resolveHeadlessOutputFormat(effectiveHeadless, outputFormat)
	if err != nil {
		return err
	}
	// Once a structured headless mode is recognized, every startup/runtime failure must
	// still produce exactly one result envelope. RunHeadlessWithOptions writes
	// its own terminal envelope; this defer covers failures before execution
	// begins (CLI validation, config/auth, app init, and exact resume).
	jsonEnvelopeWritten := false
	failureKind := "cli"
	startupRequestID := ""
	failureSessionID := strings.TrimSpace(resumeSession)
	if strings.TrimSpace(sessionID) != "" {
		failureSessionID = strings.TrimSpace(sessionID)
	}
	sdkRuntime := false
	defer func() {
		if runErr == nil || !effectiveHeadless || !isStructuredHeadlessOutput(headlessFormat) || jsonEnvelopeWritten {
			return
		}
		var out io.Writer = os.Stdout
		if sdkRuntime {
			out = &claudeStreamWriter{out: os.Stdout}
		}
		if startupRequestID != "" {
			if encodeErr := writeHeadlessControl(os.Stdout, startupRequestID, nil, runErr); encodeErr != nil {
				runErr = errors.Join(runErr, encodeErr)
			}
		}
		if encodeErr := writeHeadlessFailure(out, failureSessionID, failureKind, runErr, trace.Snapshot()); encodeErr != nil {
			runErr = errors.Join(runErr, encodeErr)
		}
	}()

	failureKind = "validation"
	headlessInputFormat, err := resolveHeadlessInputFormat(effectiveHeadless, inputFormat, headlessFormat)
	if err != nil {
		return err
	}
	sdkRuntime = verbose && headlessInputFormat == headlessInputStreamJSON && headlessFormat == app.HeadlessOutputStreamJSON
	if headlessInputFormat == headlessInputStreamJSON {
		if strings.TrimSpace(prompt) != "" || strings.TrimSpace(strings.Join(args, " ")) != "" {
			return fmt.Errorf("--input-format stream-json reads prompts from stdin; do not also pass --prompt or positional input")
		}
		if stdinIsTerminal(cmd) {
			return fmt.Errorf("--input-format stream-json requires redirected stdin")
		}
	}
	initialThinking, err := resolveSDKLaunchThinking(cmd, sdkRuntime)
	if err != nil {
		return err
	}
	var launch *sdkMCPLaunchOptions
	if awaitSDKInitialize || len(sdkMCPConfigSources) > 0 {
		if !verbose || headlessInputFormat != headlessInputStreamJSON || headlessFormat != app.HeadlessOutputStreamJSON {
			return fmt.Errorf("--await-initialize and --mcp-config require SDK stream-json input and output")
		}
		servers, err := sdkMCPLaunchConfig(sdkMCPConfigSources)
		if err != nil {
			return err
		}
		launch = &sdkMCPLaunchOptions{awaitInitialize: awaitSDKInitialize, servers: servers}
	}
	if err := validateHeadlessExecutionLimits(effectiveHeadless, headlessTurns, headlessLimit, headlessBudget); err != nil {
		return err
	}
	flagChanged := func(name string, nonEmptyFallback bool) bool {
		if cmd == nil {
			return nonEmptyFallback
		}
		return cmd.Flags().Changed(name)
	}
	var flagSettings claudesources.FlagSettings
	settingsFlag := flagChanged("settings", claudeFlagSettings != "")
	var initializeDenies []string
	if flagChanged("initialize-fields", sdkInitializeFieldList != "") {
		failureKind = "sdk_initialize"
		if !sdkRuntime || !awaitSDKInitialize {
			return fmt.Errorf("--initialize-fields requires --await-initialize and SDK stream-json input and output")
		}
		fields, err := parseSDKInitializeFields(sdkInitializeFieldList)
		if err != nil {
			return err
		}
		if fields.settings && settingsFlag {
			return fmt.Errorf("cannot pass --settings when initialize supplies settings")
		}
		if fields.disallowedTools && flagChanged("disallowedTools", len(deniedToolsCompat) > 0) {
			return fmt.Errorf("cannot pass --disallowedTools when initialize supplies disallowedTools")
		}
		boot, err := readSDKInitializeBootstrap(cmd.InOrStdin(), fields)
		startupRequestID = boot.requestID
		if err != nil {
			return err
		}
		launch.bootstrap = boot
		flagSettings, initializeDenies = boot.settings, boot.disallowedTools
		failureKind = "validation"
	}
	if settingsFlag {
		var err error
		flagSettings, err = claudesources.LoadFlagSettings(claudeFlagSettings)
		if err != nil {
			return err
		}
	}
	flagHooks, err := hooks.PrepareClaudeFlagHooks(flagSettings.Hooks)
	if err != nil {
		return err
	}
	modeSelection := permissionMode
	useSettingsMode := !flagChanged("permission-mode", permissionMode != "") && !skipPermissions
	if useSettingsMode {
		modeSelection = flagSettings.Permissions.DefaultMode
	}
	resolvedPermissionMode, err := resolveCLIPermissionMode(modeSelection, skipPermissions)
	if err != nil {
		return err
	}
	if useSettingsMode && resolvedPermissionMode == cliPermissionBypass && !allowSDKBypass {
		return fmt.Errorf("settings permissions.defaultMode bypassPermissions requires explicit bypass authority")
	}
	explicitModel := flagChanged("model", model != "")
	explicitEffort := flagChanged("effort", reasoningEffort != "")
	settingSources, err := launchClaudeSettingSources(cmd)
	if err != nil {
		return err
	}
	setupCompleted := false
	applyLaunchConfig := func(cfg *config.Config) (string, error) {
		finish := cfg.TrackRunOverrides()
		defer finish()
		nativeModel, nativeProvider := cfg.Model.Name, launchModelProvider(cfg)
		if err := applyRunConfigOverrides(cfg, version, provider, model, baseURL, noSessionPersistence); err != nil {
			return "", err
		}
		if err := config.NormalizeConfig(cfg); err != nil {
			return "", err
		}
		if flagSettings.SandboxEnabled {
			if err := applyBashIsolationOverrides(cfg, false, true, noSandbox); err != nil {
				return "", err
			}
		}
		active := launchModelProvider(cfg)
		if model == "" {
			nativeModel = cfg.Model.Name
		} else if selectedProvider := config.GetProvider(active); selectedProvider != nil &&
			(active != nativeProvider || nativeModel == "" || nativeModel == config.DefaultGLMModel) {
			nativeModel = selectedProvider.DefaultModel
		}
		if !explicitModel && flagSettings.Model != nil {
			selected, err := claudesources.ResolveFlagModel(active, cfg.Model.Name, *flagSettings.Model)
			if err != nil {
				return "", fmt.Errorf("settings model: %w", err)
			}
			cfg.Model.SelectName(selected)
		}
		effort := reasoningEffort
		if !explicitEffort && flagSettings.EffortLevel != nil {
			effort = *flagSettings.EffortLevel
		} else if !explicitEffort && !bare && !cfg.Bare && settingSources.Includes(claudesources.User) &&
			config.SupportsReasoningEffort(active, cfg.Model.Name) {
			if dir, err := hooks.ClaudeUserSettingsDir(); err == nil {
				effort = claudesources.ReadUserModelEffort(dir, cfg.Model.Name)
			}
		}
		return nativeModel, applyRuntimeEffortOverride(cfg, effort)
	}
	mainAgent := strings.TrimSpace(claudeMainAgent)
	if flagChanged("agent", claudeMainAgent != "") && mainAgent == "" {
		return fmt.Errorf("--agent requires a name")
	}
	sessionAgents, err := resolveClaudeSessionAgents(claudeAgentSource, flagChanged("agents", claudeAgentSource != ""), effectiveHeadless)
	if err != nil {
		return err
	}
	resolvedDebug, err := resolveCLIDebug(cliDebugFlags{
		debug:        debugCategories,
		debugSet:     flagChanged("debug", debugCategories != ""),
		file:         debugFile,
		debugFileSet: flagChanged("debug-file", debugFile != ""),
	})
	if err != nil {
		return err
	}
	resolvedJSONSchema, err := resolveCLIJSONSchema(
		effectiveHeadless,
		headlessFormat,
		jsonSchema,
		flagChanged("json-schema", jsonSchema != ""),
	)
	if err != nil {
		return err
	}
	resolvedSystemPrompt, err := resolveCLISystemPrompt(cliSystemPromptFlags{
		replacement:     systemPrompt,
		replacementSet:  flagChanged("system-prompt", systemPrompt != ""),
		replacementFile: systemPromptFile,
		fileSet:         flagChanged("system-prompt-file", systemPromptFile != ""),
		append:          appendSystemPrompt,
		appendSet:       flagChanged("append-system-prompt", appendSystemPrompt != ""),
		appendFile:      appendSystemFile,
		appendFileSet:   flagChanged("append-system-prompt-file", appendSystemFile != ""),
	})
	if err != nil {
		return err
	}
	cliAllows := append(append([]string(nil), allowedTools...), allowedToolsCompat...)
	cliDenies := append(append(append([]string(nil), deniedTools...), deniedToolsCompat...), initializeDenies...)
	resolvedAllowedToolRules, err := resolveCLIAllowedToolRules(append(
		append([]string(nil), cliAllows...),
		flagSettings.Permissions.Allow...,
	))
	if err != nil {
		return err
	}
	resolvedDeniedToolRules, err := resolveCLIDeniedToolRules(append(
		append([]string(nil), cliDenies...),
		flagSettings.Permissions.Deny...,
	))
	if err != nil {
		return err
	}
	launchRules := permission.RunToolRules{
		Allow: resolvedAllowedToolRules,
		Ask:   flagSettings.Permissions.Ask,
	}
	launchRules, err = permission.CanonicalizeRunToolRules(launchRules)
	if err != nil {
		return err
	}
	requestedToolCeiling, err := tools.ExpandToolPresets(toolCeiling)
	if err != nil {
		return err
	}
	if flagChanged("tools", toolCeiling != nil) && requestedToolCeiling == nil {
		requestedToolCeiling = []string{}
	}
	hasRunPolicyFlags := flagChanged("tools", toolCeiling != nil) ||
		flagChanged("disallowed-tools", len(deniedTools) > 0) ||
		flagChanged("disallowedTools", len(deniedToolsCompat) > 0) ||
		len(initializeDenies) > 0 ||
		flagChanged("permission-mode", permissionMode != "") || skipPermissions ||
		flagSettings.Permissions.DefaultMode != "" || len(flagSettings.Permissions.Deny) > 0
	resumeID, err := validateResumeSelection(continueLast, resumeSession)
	if err != nil {
		if continueLast && resumeSession != "" {
			failureKind = "resume_conflict"
		} else {
			failureKind = "session_invalid_id"
		}
		return err
	}
	requestedSessionID, err := validateNewSessionSelection(sessionID, continueLast, resumeID, forkSession)
	if err != nil {
		failureKind = "session_invalid_selection"
		return err
	}
	if err := validateSessionPersistenceFlags(noSessionPersistence, continueLast, resumeID, forkSession); err != nil {
		return err
	}
	restoreBareEnv, err := configureBareEnvironment(bare)
	if err != nil {
		return err
	}
	defer restoreBareEnv()
	if resolvedDebug.enabled {
		if err := logging.EnablePathLogging(
			resolvedDebug.path, resolvedDebug.level, resolvedDebug.filter); err != nil {
			return fmt.Errorf("enable debug logging: %w", err)
		}
		defer func() { trace.Phase("debug_log_close"); logging.Close() }()
		logging.Debug("debug logging enabled",
			"category", "startup",
			"path", logging.CurrentLogPath(),
			"filter", resolvedDebug.filter,
			"level", resolvedDebug.level)
		defer func() {
			if runErr != nil {
				logging.Error("gokin run failed",
					"category", "lifecycle",
					"failure_kind", failureKind,
					"session_id", failureSessionID,
					"error", runErr)
				return
			}
			logging.Info("gokin run completed",
				"category", "lifecycle",
				"session_id", failureSessionID)
		}()
	}

	resolvedPrompt := prompt
	trace.Phase("input")
	if effectiveHeadless {
		failureKind = "input"
		if headlessInputFormat == headlessInputText {
			pipedInput, inputErr := readHeadlessStdin(cmd)
			if inputErr != nil {
				return inputErr
			}
			resolvedPrompt, inputErr = resolveHeadlessPrompt(prompt, args, pipedInput, true)
			if inputErr != nil {
				return inputErr
			}
		}
	} else {
		resolvedPrompt, err = resolveInteractivePrompt(prompt, args)
		if err != nil {
			return err
		}
	}

	// Bind the process to an explicit --config BEFORE anything can write a
	// config file. The wizard below resolves the config location itself, so a
	// late binding would send the API key to the default location while the run
	// keeps reading the file the operator named.
	if strings.TrimSpace(cfgFile) != "" {
		config.SetExplicitConfigPath(cfgFile)
	}

	// Run setup wizard if requested
	if runSetup {
		failureKind = "setup"
		if effectiveHeadless {
			// The auto-invoked path below (triggered by ErrMissingAuth) has
			// always refused to run the wizard in headless mode; the
			// explicit --setup flag lacked the same guard, so
			// `--headless --setup` either blocked forever on stdin (a live
			// TTY) or died with a confusing "EOF" (redirected/closed stdin)
			// instead of headless mode's documented "never block, fail
			// clearly" contract.
			return fmt.Errorf("--setup requires an interactive terminal; it cannot run with --headless")
		}
		if err := setup.RunSetupWizardFor(provider, model); err != nil {
			return err
		}
		setupCompleted = true
		// Continue to start the app after setup
	}

	// Load configuration
	failureKind = "configuration"
	trace.Phase("configuration")
	cfg, err := loadConfiguredConfig(cfgFile)
	if err != nil {
		return fmt.Errorf("failed to load config: %w", err)
	}

	defaultModel, err := applyLaunchConfig(cfg)
	if err != nil {
		return err
	}
	applyBareRunConfig(cfg, bare)
	applyDebugRunConfig(cfg, resolvedDebug)
	logging.Debug("runtime configuration resolved",
		"category", "startup",
		"provider", cfg.API.ActiveProvider,
		"model", cfg.Model.Name,
		"headless", effectiveHeadless,
		"bare", cfg.Bare)

	// Validate configuration - if no API key, run setup wizard automatically
	if err := cfg.Validate(); err != nil {
		if errors.Is(err, config.ErrMissingAuth) {
			if effectiveHeadless || setupCompleted {
				if p := config.GetProvider(cfg.ModelProvider()); p != nil && len(p.EnvVars) > 0 {
					return fmt.Errorf("missing authentication for %s: set %s or run gokin --setup --provider %s", p.DisplayName, p.EnvVars[0], p.Name)
				}
				return err
			}
			// No API key configured - run setup wizard
			setupProvider := provider
			if setupProvider == "" && model == "" && cfg.ModelProvider() != "glm" {
				setupProvider = cfg.ModelProvider()
			}
			if err := setup.RunSetupWizardFor(setupProvider, model); err != nil {
				return err
			}
			setupCompleted = true
			// Reload config after setup
			cfg, err = loadConfiguredConfig(cfgFile)
			if err != nil {
				return fmt.Errorf("failed to load config: %w", err)
			}
			defaultModel, err = applyLaunchConfig(cfg)
			if err != nil {
				return err
			}
			applyBareRunConfig(cfg, bare)
			applyDebugRunConfig(cfg, resolvedDebug)
			// Re-validate
			if err := cfg.Validate(); err != nil {
				return err
			}
		} else {
			return err
		}
	}

	if cmd.Flags().Changed("deferred-schemas") {
		cfg.Tools.DeferredSchemas = deferredSchemas
	}

	// Get working directory
	failureKind = "app_init"
	workDir, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("failed to get working directory: %w", err)
	}
	launchDir := workDir
	var launchHookBinding *chat.HookWorktreeBinding
	var launchWorktreeOwner gitexec.CreatedWorktree
	if backgroundWorker != nil {
		workDir, err = backgroundWorker.resolveWorkDir(cmd.Context(), launchDir)
		if err != nil {
			return err
		}
		if resumeID == "" && !continueLast {
			launchHookBinding = backgroundWorker.hookWorktree
		}
	} else if flagChanged("worktree", false) {
		preserveExisting := cfg.Tools.Bash.Sandbox || cfg.Tools.Bash.RequireSandbox || resumeID != "" || continueLast
		hookSessionID := requestedSessionID
		if resumeID != "" {
			hookSessionID = resumeID
		}
		if hookSessionID == "" {
			hookSessionID = uuid.NewString()
		}
		hookCtx := hooks.ContextWithRuntimeInfo(cmd.Context(), hooks.RuntimeInfo{
			SessionID: hookSessionID, ProjectDir: launchDir, PermissionMode: string(resolvedPermissionMode),
		})
		var hookCreated bool
		var owner *gitexec.CreatedWorktree
		if !effectiveHeadless && resumeID == "" && !continueLast {
			owner = &launchWorktreeOwner
		}
		workDir, hookCreated, err = launchWorktreeWithHooksAndOwnership(hookCtx, launchDir, launchWorktreeName, settingSources, flagSettings, flagHooks, cfg, preserveExisting, false, owner)
		if err != nil {
			return err
		}
		if hookCreated && resumeID == "" && !continueLast {
			requestedSessionID = hookSessionID
			if cfg.Session.Enabled || !effectiveHeadless {
				launchHookBinding, err = chat.NewHookWorktreeBinding(launchDir, workDir)
				if err != nil {
					return fmt.Errorf("bind hook-created worktree: %w", err)
				}
			}
		}
	}
	requestedPermissionMode := resolvedPermissionMode
	if requestedPermissionMode == cliPermissionInherit {
		requestedPermissionMode = configuredPermissionMode(cfg)
	}
	requestedPolicy := &chat.SessionRunPolicy{
		ToolCeiling: requestedToolCeiling, DeniedRules: resolvedDeniedToolRules,
		PermissionMode: string(requestedPermissionMode),
	}
	failureKind = "resume_failed"
	workDir, policySession, err := loadLaunchWorkspacePolicy(cmd.Context(), workDir, resumeID, continueLast,
		backgroundWorker == nil && !flagChanged("worktree", false),
		!flagChanged("worktree", false) && (backgroundWorker == nil || backgroundWorker.launchDir == ""),
		!flagChanged("worktree", false) && (backgroundWorker == nil || backgroundWorker.launchDir == ""))
	if err != nil {
		failureKind = sessionPreparationErrorKind(err, true)
		return err
	}
	if backgroundWorker == nil && !flagChanged("worktree", false) {
		if err := preserveForegroundWorktree(workDir); err != nil {
			return err
		}
	}
	var storedPolicy *chat.SessionRunPolicy
	preparedResumeID, preparedContinue := resumeID, continueLast
	if policySession != nil {
		storedPolicy = policySession.RunPolicy
		// Pin the selected identity through app construction and writer ownership.
		preparedResumeID, preparedContinue = policySession.ID, false
		failureSessionID = policySession.ID
	}
	failureKind = "tool_policy"
	startupPolicy, _, err := effectiveSessionRunPolicy(storedPolicy, requestedPolicy, resetSessionPolicy)
	if err != nil {
		return err
	}
	if resolvedPermissionMode != cliPermissionInherit || storedPolicy != nil && !resetSessionPolicy {
		bootMode := cliPermissionMode(startupPolicy.PermissionMode)
		if sdkRuntime && bootMode == cliPermissionAcceptEdits {
			// SDK mode grants are overlays so switching back removes them.
			bootMode = cliPermissionDefault
		}
		if err := applyCLIPermissionMode(cfg, bootMode); err != nil {
			return err
		}
	}
	if sdkRuntime {
		// The SDK manager applies bypass as a permission overlay. Keep native
		// execution checks enabled even when the launch disabled the sandbox.
		cfg.Permission.Enabled = true
		cfg.Plan.RequireApproval = true
		if sdkThinkingMode == "adaptive" {
			cfg.Model.ThinkingMode = config.ThinkingModeAuto
			cfg.Model.ThinkingBudget = 0
			cfg.Model.EnableThinking = false
		}
	}
	resolvedPermissionMode = cliPermissionMode(startupPolicy.PermissionMode)

	// --add-dir grants (repeatable): resolve, refuse ungrantable locations, and
	// append in-memory only (never persisted).
	// Works for interactive, headless, and eval launches; the builder propagates
	// AllowedDirs to every path-scoping tool and seeds the agent runner at boot.
	// A refused --add-dir is a bad argument, not a resume problem.
	failureKind = "validation"
	additionalAgentDirs, err := applyAddDirFlags(cfg, addDirs)
	if err != nil {
		return err
	}
	var foregroundCheckout foregroundWorktree
	var foregroundHookCheckout foregroundHookWorktree
	var worktreeRuntimeKey string
	if backgroundWorker == nil {
		hookBinding := launchHookBinding
		if hookBinding == nil && policySession != nil && policySession.WorkDir == workDir {
			hookBinding = policySession.HookWorktree
		}
		if hookBinding != nil {
			foregroundHookCheckout, err = openForegroundHookWorktree(cmd.Context(), workDir, hookBinding)
		} else {
			foregroundCheckout, err = openForegroundWorktree(workDir)
			// A launch from an existing checkout can run without a lease when
			// the lease file cannot be opened for writing. The empty binding
			// keeps it ineligible for exit cleanup.
			var openErr *os.PathError
			if !flagChanged("worktree", false) && errors.As(err, &openErr) && openErr.Op == "open" &&
				(errors.Is(openErr, os.ErrPermission) || errors.Is(openErr, syscall.EROFS)) {
				err = nil
			}
		}
		if err != nil {
			return err
		}
		defer foregroundCheckout.release()
		defer foregroundHookCheckout.release()
		if hookBinding != nil {
			worktreeRuntimeKey = hookBinding.LaunchIdentity + "\x00" + hookBinding.CheckoutIdentity
		} else if checkout := foregroundCheckout.checkout; checkout.Path != "" {
			rootID, rootErr := chat.WorktreeDirectoryIdentity(checkout.Path)
			adminID, adminErr := chat.WorktreeDirectoryIdentity(checkout.AdminDir)
			if rootErr == nil && adminErr == nil {
				worktreeRuntimeKey = checkout.Path + "\x00" + rootID + "\x00" + adminID
			}
		}
	}
	if workDir != launchDir {
		if err := os.Chdir(workDir); err != nil {
			return fmt.Errorf("enter worktree: %w", err)
		}
		defer func() {
			if err := os.Chdir(launchDir); err != nil {
				runErr = errors.Join(runErr, fmt.Errorf("restore launch directory: %w", err))
			}
		}()
	}

	// Create the application
	startupToolDenies := optionalRuntimeDeniesForCLIRules(startupPolicy.DeniedRules)
	application, err := app.NewWithOptions(cfg, workDir, app.BuildOptions{
		Lifecycle:                 trace,
		NonInteractive:            effectiveHeadless,
		SyncDeclaredPlugins:       true,
		Bare:                      bare,
		NoPlugins:                 noPlugins,
		PluginDirs:                pluginDirs,
		AdditionalAgentDirs:       additionalAgentDirs,
		ClaudeSessionAgents:       sessionAgents,
		ClaudeSettingSources:      settingSources,
		ClaudeFlagHooks:           flagHooks,
		ClaudeWorktreeBaseRef:     flagSettings.WorktreeBaseRef,
		ClaudeWorktreeSettingsDir: launchDir,
		WorktreeRuntimeKey:        worktreeRuntimeKey,
		IdentifyActiveWorktree:    identifyActiveWorktree,
		ValidateActiveWorktree:    validateActiveWorktree,
		BindActiveWorktreeOwner:   bindSessionWorktreeOwner,
		ResumeActiveWorktree:      policySession != nil && policySession.ActiveWorktree != nil,
		CreateSessionWorktree: func(ctx context.Context, cwd, name string) (string, gitexec.CreatedWorktree, error) {
			review, err := parseWorktreeReview(name)
			if err != nil {
				return "", gitexec.CreatedWorktree{}, err
			}
			if review.number != "" {
				return "", gitexec.CreatedWorktree{}, fmt.Errorf("EnterWorktree expects a local name")
			}
			var created gitexec.CreatedWorktree
			path, _, err := launchWorktreeWithHooksAndOwnership(ctx, cwd, name, settingSources, flagSettings, flagHooks, cfg, true, false, &created)
			return path, created, err
		},
		StartupToolCapabilityAllowed: startupPolicy.ToolCeiling,
		StartupToolCapabilityDenied:  startupToolDenies,
	})
	if err != nil {
		return fmt.Errorf("failed to create application: %w", err)
	}
	if effectiveHeadless {
		defer func() { trace.Phase("plugin_refresh_close"); application.ClosePluginStartupRefresh() }()
	}
	trace.Phase("run_policy")
	logging.Debug("application initialized",
		"category", "startup",
		"work_dir", workDir,
		"tools", application.GetToolRegistry().Names())
	if err := application.ConfigureRunSystemPrompt(
		resolvedSystemPrompt.replacement, resolvedSystemPrompt.append); err != nil {
		return err
	}
	failureKind = "tool_policy"
	launchRules.Deny = startupPolicy.DeniedRules
	if err := application.ConfigureRunPermissionRules(launchRules); err != nil {
		return err
	}
	capabilityDenies, err := capabilityDeniesForCLIRules(
		application.GetToolRegistry().Names(), startupPolicy.DeniedRules)
	if err != nil {
		return err
	}
	// Validate the actual request too: intersection must not hide a CLI typo.
	if err := validateRunToolNames(application.GetToolRegistry().Names(), requestedToolCeiling); err != nil {
		return err
	}
	if err := application.ConfigureToolCapability(startupPolicy.ToolCeiling, capabilityDenies); err != nil {
		return err
	}
	if !bare && !cfg.Bare {
		sweepCtx, stopSweep := context.WithTimeout(cmd.Context(), 3*time.Second)
		sweepDone := make(chan struct{})
		defer func() { <-sweepDone }()
		go func() {
			defer close(sweepDone)
			defer stopSweep()
			userDir, err := hooks.ClaudeUserSettingsDir()
			if err != nil {
				return
			}
			days, err := hooks.ClaudeWorktreeRetentionDays(launchDir, userDir, hooks.ClaudeManagedSettingsDir(),
				settingSources, flagSettings.CleanupPeriodDays)
			// Nothing on disk can be older than a cutoff before year 1.
			if err == nil && days <= 365*(time.Now().Year()-1) {
				cutoff := time.Now().AddDate(0, 0, -days)
				agent.SweepSubagentWorktrees(sweepCtx, workDir, cutoff)
				sweepBackgroundWorktrees(sweepCtx, workDir, cutoff)
			}
		}()
	}

	failureKind = "resume_failed"
	trace.Phase("session_prepare")
	restoreSession := application.ResumeSession
	removedWorktree := policySession != nil && filepath.Clean(policySession.WorkDir) != filepath.Clean(workDir)
	if removedWorktree {
		restoreSession = func(id string) error {
			return application.ResumeRemovedWorktreeSession(id, func(saved *chat.SessionState) bool {
				if policySession.HookWorktree != nil {
					return saved.WorkDir == policySession.WorkDir && saved.HookWorktree != nil &&
						*saved.HookWorktree == *policySession.HookWorktree && saved.HookWorktree.MatchesLaunch(workDir) &&
						missingHookCheckout(saved.WorkDir)
				}
				return saved.WorkDir == policySession.WorkDir && saved.WorktreeRepositoryID == policySession.WorktreeRepositoryID &&
					removedSessionWorktree(cmd.Context(), workDir, saved)
			})
		}
	} else if policySession != nil && policySession.HookWorktree != nil && workDir != launchDir &&
		backgroundWorker == nil && !flagChanged("worktree", false) {
		restoreSession = func(id string) error {
			state, err := loadSavedHookWorktree(launchDir, id)
			if err != nil {
				return err
			}
			if state.WorkDir != workDir || *state.HookWorktree != *policySession.HookWorktree {
				return fmt.Errorf("session worktree binding changed during startup")
			}
			if err := verifySavedHookCheckout(cmd.Context(), launchDir, workDir); err != nil {
				return err
			}
			return application.ResumeSession(id)
		}
	}
	sessionLease, selectedSessionID, err := prepareSessionForRun(
		application, cfg.Session.Enabled, preparedResumeID, preparedContinue, requestedSessionID, forkSession, restoreSession)
	if selectedSessionID != "" {
		failureSessionID = selectedSessionID
	}
	logging.Debug("session prepared",
		"category", "session",
		"session_id", selectedSessionID,
		"resume", resumeID != "" || continueLast,
		"fork", forkSession,
		"persistent", cfg.Session.Enabled)
	if err != nil {
		failureKind = sessionPreparationErrorKind(err, resumeID != "" || continueLast)
		return err
	}
	if removedWorktree {
		fmt.Fprintf(cmd.ErrOrStderr(), "Notice: the worktree %s for this session no longer exists. Resuming in %s.\n", policySession.WorkDir, workDir)
	}
	if cfg.Session.Enabled {
		switch {
		case launchHookBinding != nil:
			application.GetSession().BindWorkspace(workDir, "", launchHookBinding)
		case policySession == nil || policySession.HookWorktree == nil || removedWorktree:
			application.GetSession().BindWorkspace(workDir, sessionWorktreeRepositoryID(cmd.Context(), workDir), nil)
		}
	}
	if backgroundWorker != nil {
		trace.Phase("background_session_publish")
		if err := backgroundWorker.setSessionID(selectedSessionID); err != nil {
			if sessionLease != nil {
				_ = sessionLease.Release()
			}
			failureKind = "background_persistence"
			return fmt.Errorf("publish background session identity: %w", err)
		}
	}
	if sessionLease != nil {
		trace.Phase("session_lease_adopt")
		if err := application.AdoptSessionWriterLease(sessionLease); err != nil {
			_ = sessionLease.Release()
			failureKind = "session_lease"
			return fmt.Errorf("adopt session writer lease: %w", err)
		}
		defer func() {
			trace.Phase("session_lease_release")
			if releaseErr := application.ReleaseSessionWriterLease(); releaseErr != nil {
				// Descriptor-owned OS locks are released by process exit even if
				// the explicit unlock reports an error; keep the already-emitted
				// JSON status aligned with the process exit code.
				fmt.Fprintf(os.Stderr, "Warning: failed to release session writer lease: %v\n", releaseErr)
			}
		}()
	}
	failureKind = "tool_policy"
	storedPolicy = application.GetSession().RunPolicy()
	effectivePolicy, narrowed, err := effectiveSessionRunPolicy(storedPolicy, requestedPolicy, resetSessionPolicy)
	if err != nil {
		return err
	}
	// A writer may have changed the saved policy between selection and lease
	// acquisition. Tool limits can be reapplied here; mode consumers were built
	// at startup, so a changed mode requires a fresh construction.
	if effectivePolicy.PermissionMode != startupPolicy.PermissionMode {
		return fmt.Errorf("session permission policy changed during startup; retry --resume %s", selectedSessionID)
	}
	capabilityDenies, err = capabilityDeniesForCLIRules(application.GetToolRegistry().Names(), effectivePolicy.DeniedRules)
	if err != nil {
		return err
	}
	if err := application.ConfigureToolCapability(effectivePolicy.ToolCeiling, capabilityDenies); err != nil {
		return err
	}
	launchRules.Deny = effectivePolicy.DeniedRules
	if err := application.ConfigureRunPermissionRules(launchRules); err != nil {
		return err
	}
	if missing, err := application.RestoreActiveWorktree(cmd.Context()); err != nil {
		failureKind = "resume_failed"
		return err
	} else if missing != "" {
		fmt.Fprintf(cmd.ErrOrStderr(), "Notice: the active worktree %s no longer exists. Resuming in %s.\n", missing, workDir)
	}
	if sdkRuntime {
		inherited := storedPolicy
		if resetSessionPolicy {
			inherited = nil
		}
		application.ConfigureSDKPermissionModes(effectivePolicy.PermissionMode,
			sdkAllowedPermissionModes(inherited, allowSDKBypass || effectivePolicy.PermissionMode == "bypassPermissions"))
		application.ConfigureSDKThinkingBudget(initialThinking)
		application.ConfigureSDKLaunchSettings(defaultModel, flagSettings)
		// Both lists were already validated by the permission parser above.
		allow, _ := permission.SplitToolRuleList(strings.Join(cliAllows, " "))
		deny, _ := permission.SplitToolRuleList(strings.Join(cliDenies, " "))
		application.ConfigureSDKPermissionListing(allow, deny, additionalAgentDirs)
	}
	savedMainAgent := mainAgent == "" && effectivePolicy.MainAgent != ""
	if savedMainAgent {
		mainAgent = effectivePolicy.MainAgent
	}
	configuredMainAgent := false
	if mainAgent == "" {
		selection, err := application.GetHooksManager().ClaudeMainAgentSettingWithFlag(flagSettings.Agent)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Warning: unable to load default main agent: %v\n", err)
		} else if selection != "" {
			mainAgent, configuredMainAgent = selection, true
		}
	}
	if storedPolicy != nil || hasRunPolicyFlags || resetSessionPolicy || mainAgent != "" {
		application.GetSession().SetRunPolicy(effectivePolicy)
		if cfg.Session.Enabled {
			if err := application.PersistRunPolicy(); err != nil {
				return fmt.Errorf("persist session run policy: %w", err)
			}
		}
	}
	application.ConfigureMainAgentSelection(app.MainAgentOptions{
		Name: mainAgent, ExplicitModel: explicitModel || flagSettings.Model != nil,
		ExplicitEffort: explicitEffort || flagSettings.EffortLevel != nil,
		Resumed:        preparedResumeID != "" || preparedContinue, FromSession: savedMainAgent, FromSettings: configuredMainAgent,
	})
	if !sdkRuntime {
		if err := application.ActivateMainAgent(cmd.Context()); err != nil {
			return err
		}
	}
	if narrowed {
		noticeRetainedRunPolicy(os.Stderr, storedPolicy)
	}
	warnScopedGitDenies(os.Stderr, application.GetToolRegistry().Names(), effectivePolicy)

	if effectiveHeadless {
		defer func() { trace.Phase("language_servers_close"); application.CloseLanguageServers() }()
	}
	defer func() { trace.Phase("session_end_hooks"); application.EndSessionHooks(context.Background(), "other") }()
	if effectiveHeadless {
		failureKind = "execution"
		jsonEnvelopeWritten = isStructuredHeadlessOutput(headlessFormat)
		forwardText := forwardSubagentText
		if !cmd.Flags().Changed("forward-subagent-text") {
			forwardText, _ = strconv.ParseBool(strings.TrimSpace(os.Getenv("CLAUDE_CODE_FORWARD_SUBAGENT_TEXT")))
		}
		opts := app.HeadlessOptions{
			SDKProtocol:            verbose && headlessFormat == app.HeadlessOutputStreamJSON,
			IncludePartialMessages: includePartialMessages,
			ForwardSubagentText:    forwardText,
			Lifecycle:              trace,
			OutputFormat:           headlessFormat,
			Stdout:                 os.Stdout,
			Stderr:                 os.Stderr,
			JSONSchema:             resolvedJSONSchema,
			MaxTurns:               headlessTurns,
			Timeout:                headlessLimit,
			MaxBudgetUSD:           headlessBudget,
			StrictPermissions:      strictPermissions,
			PermissionMode:         string(resolvedPermissionMode),
			Brief:                  brief,
			NoSelfReview:           noSelfReview,
		}
		if verbose && headlessFormat == app.HeadlessOutputStreamJSON {
			cwd, _ := os.Getwd()
			opts.Stdout = &claudeStreamWriter{out: opts.Stdout, model: application.GetMainClient().GetModel(), cwd: cwd, permission: string(resolvedPermissionMode), tools: application.SDKToolNames()}
		}
		if headlessInputFormat == headlessInputStreamJSON {
			failureKind = "input"
			return runHeadlessInputStream(
				cmd.Context(), application, cmd.InOrStdin(), opts, application.GetSession().GetID(), launch)
		}
		failureKind = "execution"
		if backgroundWorker != nil {
			return runBackgroundHeadlessLoop(
				cmd.Context(), application, resolvedPrompt, opts, backgroundWorker)
		}
		_, err := application.RunHeadlessWithOptions(cmd.Context(), resolvedPrompt, opts)
		return err
	}

	// Interactive resume is also fail-closed (prepared above): an explicitly
	// requested context must never silently turn into a fresh conversation.
	switch {
	case forkSession:
		fmt.Printf("Forked resumed context into session %s.\n", selectedSessionID)
	case resumeID != "":
		fmt.Printf("Resumed session %s.\n", resumeID)
	case continueLast:
		fmt.Println("Resumed previous session.")
	}

	// Check for updates on startup (non-blocking notification). Wrapped in
	// defer-recover so a panic inside the update path (network library bug,
	// nil-deref in update.NewUpdater, etc.) doesn't crash gokin before the
	// TUI even starts. v0.78.1 wrapped the equivalent app/ goroutines —
	// this is the cmd/ counterpart.
	if !bare {
		go func() {
			defer func() {
				if r := recover(); r != nil {
					logging.Error("update-check goroutine panicked", "panic", r)
				}
			}()
			CheckForUpdateOnStartup(cfg, application)
		}()
	}

	fmt.Println("\nStarting Gokin...")
	if err := application.RunWithInitialPrompt(resolvedPrompt); err != nil {
		return err
	}
	cleanupGit := launchWorktreeOwner.Owns(foregroundCheckout.checkout)
	cleanupHook := launchHookBinding != nil && foregroundHookCheckout.binding == launchHookBinding
	if application.InteractiveExitIdle() && cmd.Context().Err() == nil &&
		(cleanupGit || cleanupHook) && stdinIsTerminal(cmd) && term.IsTerminal(int(os.Stderr.Fd())) {
		if err := os.Chdir(launchDir); err != nil {
			return fmt.Errorf("leave worktree: %w", err)
		}
		session := application.GetSession()
		var resumeID string
		hookInfo := hooks.RuntimeInfo{SessionID: session.GetID(), ProjectDir: launchDir, PermissionMode: string(resolvedPermissionMode)}
		if cfg.Session.Enabled {
			goal := session.GoalState().Current
			if session.MessageCount() != 0 || goal != nil && goal.Status == goals.Active {
				resumeID = hookInfo.SessionID
			}
		}
		if cleanupHook {
			if cfg.Session.Enabled {
				hookInfo.TranscriptPath, err = chat.SessionSnapshotPath(hookInfo.SessionID)
				if err != nil {
					return err
				}
			}
			manager, err := worktreeHookManager(launchDir, settingSources, flagHooks, cfg)
			if err != nil {
				printKeptWorktree(cmd.ErrOrStderr(), workDir, resumeID, fmt.Sprintf("Configure WorktreeRemove: %v", err))
				return nil
			}
			ctx := hooks.ContextWithRuntimeInfo(cmd.Context(), hookInfo)
			foregroundHookCheckout.finish(ctx, manager, launchWorktreeName, resumeID, cmd.InOrStdin(), cmd.ErrOrStderr())
		} else {
			foregroundCheckout.finish(cmd.Context(), launchWorktreeOwner, launchWorktreeName, resumeID, cmd.InOrStdin(), cmd.ErrOrStderr())
		}
	}
	return nil
}

func resolveCLIJSONSchema(
	headless bool,
	format app.HeadlessOutputFormat,
	raw string,
	set bool,
) (*app.StructuredOutputSchema, error) {
	if !set {
		return nil, nil
	}
	if !headless {
		return nil, fmt.Errorf("--json-schema requires --headless or --print")
	}
	if format != app.HeadlessOutputJSON && format != app.HeadlessOutputStreamJSON {
		return nil, fmt.Errorf(
			"--json-schema requires --output-format json or stream-json")
	}
	schema, err := app.CompileStructuredOutputSchema(raw)
	if err != nil {
		return nil, err
	}
	return schema, nil
}

type cliSystemPromptFlags struct {
	replacement     string
	replacementSet  bool
	replacementFile string
	fileSet         bool
	append          string
	appendSet       bool
	appendFile      string
	appendFileSet   bool
}

type cliSystemPromptOptions struct {
	replacement *string
	append      string
}

func resolveCLISystemPrompt(flags cliSystemPromptFlags) (cliSystemPromptOptions, error) {
	if flags.replacementSet && flags.fileSet {
		return cliSystemPromptOptions{}, fmt.Errorf(
			"--system-prompt conflicts with --system-prompt-file")
	}
	if flags.appendSet && flags.appendFileSet {
		return cliSystemPromptOptions{}, fmt.Errorf(
			"--append-system-prompt conflicts with --append-system-prompt-file")
	}

	var resolved cliSystemPromptOptions
	switch {
	case flags.replacementSet:
		value := flags.replacement
		resolved.replacement = &value
	case flags.fileSet:
		value, err := readBoundedSystemPromptFile(
			flags.replacementFile, "--system-prompt-file")
		if err != nil {
			return cliSystemPromptOptions{}, err
		}
		resolved.replacement = &value
	}
	switch {
	case flags.appendSet:
		resolved.append = flags.append
	case flags.appendFileSet:
		value, err := readBoundedSystemPromptFile(
			flags.appendFile, "--append-system-prompt-file")
		if err != nil {
			return cliSystemPromptOptions{}, err
		}
		resolved.append = value
	}

	if resolved.replacement != nil {
		if err := validateCLISystemPromptText(
			"--system-prompt", *resolved.replacement); err != nil {
			return cliSystemPromptOptions{}, err
		}
	}
	if err := validateCLISystemPromptText(
		"--append-system-prompt", resolved.append); err != nil {
		return cliSystemPromptOptions{}, err
	}
	replacementBytes := 0
	if resolved.replacement != nil {
		replacementBytes = len(*resolved.replacement)
	}
	if replacementBytes+len(resolved.append) > app.MaxRunSystemPromptBytes {
		return cliSystemPromptOptions{}, fmt.Errorf(
			"combined run system prompt exceeds %d KiB limit",
			app.MaxRunSystemPromptBytes>>10)
	}
	return resolved, nil
}

func readBoundedSystemPromptFile(path, flagName string) (string, error) {
	if strings.TrimSpace(path) == "" {
		return "", fmt.Errorf("%s requires a file path", flagName)
	}
	file, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("read %s %q: %w", flagName, path, err)
	}
	defer file.Close()

	content, err := io.ReadAll(io.LimitReader(file, app.MaxRunSystemPromptBytes+1))
	if err != nil {
		return "", fmt.Errorf("read %s %q: %w", flagName, path, err)
	}
	if len(content) > app.MaxRunSystemPromptBytes {
		return "", fmt.Errorf(
			"%s file exceeds %d KiB limit",
			flagName, app.MaxRunSystemPromptBytes>>10)
	}
	value := string(content)
	if err := validateCLISystemPromptText(flagName, value); err != nil {
		return "", err
	}
	return value, nil
}

func validateCLISystemPromptText(label, value string) error {
	if len(value) > app.MaxRunSystemPromptBytes {
		return fmt.Errorf("%s exceeds %d KiB limit", label, app.MaxRunSystemPromptBytes>>10)
	}
	if !utf8.ValidString(value) {
		return fmt.Errorf("%s must contain valid UTF-8", label)
	}
	if strings.IndexByte(value, 0) >= 0 {
		return fmt.Errorf("%s must not contain a NUL byte", label)
	}
	return nil
}

func resolveHeadlessOutputFormat(headless bool, raw string) (app.HeadlessOutputFormat, error) {
	format := app.HeadlessOutputFormat(strings.ToLower(strings.TrimSpace(raw)))
	if format == "" {
		format = app.HeadlessOutputText
	}
	if format != app.HeadlessOutputText && format != app.HeadlessOutputJSON && format != app.HeadlessOutputStreamJSON {
		return "", fmt.Errorf("invalid --output-format %q (want text, json, or stream-json)", raw)
	}
	if !headless && format != app.HeadlessOutputText {
		return "", fmt.Errorf("--output-format %s requires --headless", format)
	}
	return format, nil
}

type headlessInputMode string

const (
	headlessInputText       headlessInputMode = "text"
	headlessInputStreamJSON headlessInputMode = "stream-json"
)

func resolveHeadlessInputFormat(
	headless bool,
	raw string,
	output app.HeadlessOutputFormat,
) (headlessInputMode, error) {
	format := headlessInputMode(strings.ToLower(strings.TrimSpace(raw)))
	if format == "" {
		format = headlessInputText
	}
	if format != headlessInputText && format != headlessInputStreamJSON {
		return "", fmt.Errorf("invalid --input-format %q (want text or stream-json)", raw)
	}
	if !headless && format != headlessInputText {
		return "", fmt.Errorf("--input-format %s requires --headless or --print", format)
	}
	if format == headlessInputStreamJSON && output != app.HeadlessOutputStreamJSON {
		return "", fmt.Errorf("--input-format stream-json requires --output-format stream-json")
	}
	return format, nil
}

func isStructuredHeadlessOutput(format app.HeadlessOutputFormat) bool {
	return format == app.HeadlessOutputJSON || format == app.HeadlessOutputStreamJSON
}

func validateHeadlessExecutionLimits(headless bool, maxTurns int, timeout time.Duration, maxBudgetUSD float64) error {
	if maxTurns < 0 {
		return fmt.Errorf("--max-turns must be zero or greater")
	}
	if timeout < 0 {
		return fmt.Errorf("--timeout must be zero or greater")
	}
	if maxBudgetUSD < 0 || math.IsNaN(maxBudgetUSD) || math.IsInf(maxBudgetUSD, 0) {
		return fmt.Errorf("--max-budget-usd must be finite and zero or greater")
	}
	if !headless && maxTurns != 0 {
		return fmt.Errorf("--max-turns requires --headless or --print")
	}
	if !headless && timeout != 0 {
		return fmt.Errorf("--timeout requires --headless or --print")
	}
	if !headless && maxBudgetUSD != 0 {
		return fmt.Errorf("--max-budget-usd requires --headless or --print")
	}
	return nil
}

type cliPermissionMode string

const (
	cliPermissionInherit     cliPermissionMode = ""
	cliPermissionDefault     cliPermissionMode = "default"
	cliPermissionAcceptEdits cliPermissionMode = "acceptEdits"
	cliPermissionDontAsk     cliPermissionMode = "dontAsk"
	cliPermissionBypass      cliPermissionMode = "bypassPermissions"
	cliPermissionPlan        cliPermissionMode = "plan"
)

// resolveCLIPermissionMode accepts Claude-Code-compatible spellings while
// keeping one canonical internal value. The dangerous alias is explicit
// authority to bypass prompts; combining it with a contradictory mode is
// rejected instead of silently choosing the more permissive interpretation.
func resolveCLIPermissionMode(raw string, dangerouslySkip bool) (cliPermissionMode, error) {
	normalized := strings.ToLower(strings.TrimSpace(raw))
	normalized = strings.NewReplacer("-", "", "_", "", " ", "").Replace(normalized)

	mode := cliPermissionInherit
	switch normalized {
	case "":
	case "default":
		mode = cliPermissionDefault
	case "acceptedits":
		mode = cliPermissionAcceptEdits
	case "dontask":
		mode = cliPermissionDontAsk
	case "bypasspermissions":
		mode = cliPermissionBypass
	case "plan":
		mode = cliPermissionPlan
	default:
		return "", fmt.Errorf(
			"invalid --permission-mode %q (want default, acceptEdits, dontAsk, bypassPermissions, or plan)",
			raw,
		)
	}
	if dangerouslySkip {
		if mode != cliPermissionInherit &&
			mode != cliPermissionDefault &&
			mode != cliPermissionBypass {
			return "", fmt.Errorf(
				"--dangerously-skip-permissions conflicts with --permission-mode %s",
				mode,
			)
		}
		mode = cliPermissionBypass
	}
	return mode, nil
}

var acceptEditsPermissionTools = []string{
	"write",
	"edit",
	"batch",
	"refactor",
	"copy",
	"move",
	"mkdir",
	"delete",
}

// applyCLIPermissionMode mutates only the in-memory run config. In particular,
// bypassing permission prompts does not disable the bash sandbox, directory
// boundaries, command safety validator, hooks, or invocation tool ceilings.
func applyCLIPermissionMode(cfg *config.Config, mode cliPermissionMode) error {
	if cfg == nil {
		return fmt.Errorf("config is nil")
	}
	switch mode {
	case cliPermissionInherit:
		return nil
	case cliPermissionDefault:
		cfg.Permission.Enabled = true
		cfg.Permission.DontAsk = false
		cfg.Plan.Enabled = false
		return nil
	case cliPermissionAcceptEdits:
		cfg.Permission.Enabled = true
		cfg.Permission.DontAsk = false
		cfg.Plan.Enabled = false
		if cfg.Permission.Rules == nil {
			cfg.Permission.Rules = make(map[string]string)
		}
		for _, tool := range acceptEditsPermissionTools {
			cfg.Permission.Rules[tool] = "allow"
		}
		return nil
	case cliPermissionDontAsk:
		cfg.Permission.Enabled = true
		cfg.Permission.DontAsk = true
		cfg.Plan.Enabled = false
		return nil
	case cliPermissionBypass:
		cfg.Permission.Enabled = false
		cfg.Permission.DontAsk = false
		cfg.Plan.Enabled = false
		return nil
	case cliPermissionPlan:
		cfg.Permission.Enabled = true
		cfg.Permission.DontAsk = false
		cfg.Plan.Enabled = true
		// Exiting plan mode remains an explicit approval boundary. In headless
		// mode no interactive approver exists, so mutations stay fail-closed.
		cfg.Plan.RequireApproval = true
		return nil
	default:
		return fmt.Errorf("unsupported permission mode %q", mode)
	}
}

func resolveCLIAllowedToolRules(values []string) ([]string, error) {
	if len(values) == 0 {
		return nil, nil
	}
	rules, err := permission.ParseTemporaryToolGrantList(strings.Join(values, " "))
	if err != nil {
		return nil, fmt.Errorf("invalid --allowedTools/--allowed-tools: %w", err)
	}
	return rules, nil
}

func resolveCLIDeniedToolRules(values []string) ([]string, error) {
	if len(values) == 0 {
		return nil, nil
	}
	rules, err := permission.ParseTemporaryToolDenyList(strings.Join(values, " "))
	if err != nil {
		return nil, fmt.Errorf("invalid --disallowedTools/--disallowed-tools: %w", err)
	}
	return rules, nil
}

// capabilityDeniesForCLIRules expands bare/wildcard deny rules against the
// current registry so matching tools disappear from the model schema. Scoped
// Bash rules remain visible and are enforced by the permission manager.
// Runtime deny matching also remains installed for hallucinated/late tools.
func capabilityDeniesForCLIRules(available, rules []string) ([]string, error) {
	if len(rules) == 0 {
		return nil, nil
	}
	availableSet := make(map[string]bool, len(available))
	for _, name := range available {
		availableSet[name] = true
	}
	deniedSet := make(map[string]bool)
	for _, rule := range rules {
		if strings.ContainsRune(rule, '(') {
			continue
		}
		matched := false
		for _, name := range available {
			if permission.ToolDenyRuleMatchesName(rule, name) {
				deniedSet[name] = true
				matched = true
			}
		}
		// Optional runtimes may be absent because this invocation's own deny
		// policy let Builder skip their startup. Retain that deny in the final
		// executor ceiling instead of rejecting it as an unknown tool.
		for _, name := range []string{"repl_exec", "harness"} {
			if !availableSet[name] && permission.ToolDenyRuleMatchesName(rule, name) {
				matched = true
			}
		}
		// SDK-hosted MCP tools join after the CLI resolves startup policy.
		// Retain their exact denies for the same runtime permission checks.
		if !strings.ContainsRune(rule, '*') && !matched && !availableSet[rule] && !strings.HasPrefix(rule, "mcp__") {
			return nil, fmt.Errorf(
				"unknown tool in --disallowedTools/--disallowed-tools: %s", rule)
		}
	}
	denied := make([]string, 0, len(deniedSet))
	for name := range deniedSet {
		denied = append(denied, name)
	}
	sort.Strings(denied)
	if len(denied) == 0 {
		return nil, nil
	}
	return denied, nil
}

func optionalRuntimeDeniesForCLIRules(rules []string) []string {
	denied := make([]string, 0, 2)
	for _, name := range []string{"repl_exec", "harness"} {
		for _, rule := range rules {
			if !strings.ContainsRune(rule, '(') && permission.ToolDenyRuleMatchesName(rule, name) {
				denied = append(denied, name)
				break
			}
		}
	}
	if len(denied) == 0 {
		return nil
	}
	return denied
}

type headlessInputRunner interface {
	RunHeadlessWithOptions(context.Context, string, app.HeadlessOptions) (app.HeadlessResult, error)
}

type headlessStreamInputRecord struct {
	SchemaVersion int             `json:"schema_version,omitempty"`
	Type          string          `json:"type"`
	Prompt        string          `json:"prompt,omitempty"`
	Message       json.RawMessage `json:"message,omitempty"`
}

type headlessStreamInputMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

type headlessStreamInputTextBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

func parseHeadlessStreamInput(data []byte) (string, error) {
	var record headlessStreamInputRecord
	if err := json.Unmarshal(data, &record); err != nil {
		return "", fmt.Errorf("decode JSON: %w", err)
	}
	if record.SchemaVersion != 0 && record.SchemaVersion != app.HeadlessSchemaVersion {
		return "", fmt.Errorf(
			"unsupported schema_version %d (want %d)",
			record.SchemaVersion, app.HeadlessSchemaVersion)
	}
	record.Type = strings.ToLower(strings.TrimSpace(record.Type))
	if record.Type != "user" {
		return "", fmt.Errorf("type must be %q", "user")
	}

	direct := strings.TrimSpace(record.Prompt)
	hasMessage := len(record.Message) > 0 && string(record.Message) != "null"
	if direct != "" && hasMessage {
		return "", fmt.Errorf("use either prompt or message, not both")
	}
	if direct != "" {
		return direct, nil
	}
	if !hasMessage {
		return "", fmt.Errorf("user record requires prompt or message")
	}

	var message headlessStreamInputMessage
	if err := json.Unmarshal(record.Message, &message); err != nil {
		return "", fmt.Errorf("decode message: %w", err)
	}
	if strings.ToLower(strings.TrimSpace(message.Role)) != "user" {
		return "", fmt.Errorf("message.role must be %q", "user")
	}
	if len(message.Content) == 0 || string(message.Content) == "null" {
		return "", fmt.Errorf("message.content is required")
	}

	var content string
	if err := json.Unmarshal(message.Content, &content); err == nil {
		content = strings.TrimSpace(content)
		if content == "" {
			return "", fmt.Errorf("message.content must not be empty")
		}
		return content, nil
	}

	var blocks []headlessStreamInputTextBlock
	if err := json.Unmarshal(message.Content, &blocks); err != nil {
		return "", fmt.Errorf("message.content must be a string or an array of text blocks")
	}
	texts := make([]string, 0, len(blocks))
	for i, block := range blocks {
		if strings.ToLower(strings.TrimSpace(block.Type)) != "text" {
			return "", fmt.Errorf("message.content[%d].type must be %q", i, "text")
		}
		if text := strings.TrimSpace(block.Text); text != "" {
			texts = append(texts, text)
		}
	}
	content = strings.Join(texts, "\n")
	if content == "" {
		return "", fmt.Errorf("message.content must contain non-empty text")
	}
	return content, nil
}

// readHeadlessStdin bounds only the first byte of redirected text input.
// A timed-out read may remain blocked until EOF or one byte arrives. It can
// consume at most that byte, and its buffered result never blocks on delivery.
// Text headless startup owns stdin for the process and never reads it again;
// do not reuse this helper for stream-json or a reader with another consumer.
func readHeadlessStdin(cmd *cobra.Command) (string, error) {
	if cmd == nil {
		return "", nil
	}
	reader := cmd.InOrStdin()
	if reader == nil {
		return "", nil
	}
	if file, ok := reader.(*os.File); ok && term.IsTerminal(int(file.Fd())) {
		return "", nil
	}
	type firstRead struct {
		data []byte
		err  error
	}
	ready := make(chan firstRead, 1)
	go func() {
		data, err := io.ReadAll(io.LimitReader(reader, 1))
		ready <- firstRead{data, err}
	}()
	wait := headlessStdinFirstByteTimeout
	timer := time.NewTimer(wait)
	defer timer.Stop()
	var first firstRead
	select {
	case first = <-ready:
		if first.err != nil {
			return "", fmt.Errorf("read headless stdin: %w", first.err)
		}
		if len(first.data) == 0 {
			return "", nil // Immediate EOF, including /dev/null.
		}
	case <-timer.C:
		fmt.Fprintf(cmd.ErrOrStderr(), "Warning: no stdin data received in %s, proceeding without it. If piping from a slow command, redirect stdin explicitly: < /dev/null\n", wait)
		return "", nil
	}
	data, err := io.ReadAll(io.LimitReader(io.MultiReader(strings.NewReader(string(first.data)), reader), maxHeadlessStdinBytes+1))
	if err != nil {
		return "", fmt.Errorf("read headless stdin: %w", err)
	}
	if len(data) > maxHeadlessStdinBytes {
		return "", fmt.Errorf("headless stdin exceeds %d MiB limit", maxHeadlessStdinBytes>>20)
	}
	return string(data), nil
}

func stdinIsTerminal(cmd *cobra.Command) bool {
	if cmd == nil {
		return false
	}
	file, ok := cmd.InOrStdin().(*os.File)
	return ok && term.IsTerminal(int(file.Fd()))
}

// resolveHeadlessPrompt accepts the same automation shapes users expect from
// modern coding CLIs: a flag, one positional query, stdin, or a query plus
// piped context. Flag and positional query are mutually exclusive so a shell
// typo cannot silently change the instruction.
func resolveHeadlessPrompt(flagPrompt string, args []string, pipedInput string, allowSessionStart ...bool) (string, error) {
	flagPrompt = strings.TrimSpace(flagPrompt)
	positionalPrompt := strings.TrimSpace(strings.Join(args, " "))
	pipedInput = strings.TrimSpace(pipedInput)

	if flagPrompt != "" && positionalPrompt != "" {
		return "", fmt.Errorf("headless prompt is ambiguous: use either --prompt or a positional prompt, not both")
	}
	query := flagPrompt
	if query == "" {
		query = positionalPrompt
	}
	switch {
	case query != "" && pipedInput != "":
		return query + "\n\n" + pipedInput, nil
	case query != "":
		return query, nil
	case pipedInput != "":
		return pipedInput, nil
	default:
		if len(allowSessionStart) > 0 && allowSessionStart[0] {
			return "", nil // SessionStart may supply the first user turn.
		}
		return "", fmt.Errorf("a prompt is required in headless mode; pass --prompt, a positional prompt, or stdin")
	}
}

func resolveInteractivePrompt(flagPrompt string, args []string) (string, error) {
	flagPrompt = strings.TrimSpace(flagPrompt)
	positionalPrompt := strings.TrimSpace(strings.Join(args, " "))
	if flagPrompt != "" && positionalPrompt != "" {
		return "", fmt.Errorf("initial prompt is ambiguous: use either --prompt or a positional prompt, not both")
	}
	if flagPrompt != "" {
		return flagPrompt, nil
	}
	return positionalPrompt, nil
}

func validateResumeSelection(continueLast bool, rawID string) (string, error) {
	if continueLast && rawID != "" {
		return "", fmt.Errorf("--continue and --resume are mutually exclusive")
	}
	if rawID == "" {
		return "", nil
	}
	if strings.TrimSpace(rawID) != rawID {
		return "", fmt.Errorf("invalid --resume session ID: leading or trailing whitespace is not allowed")
	}
	if err := chat.ValidateSessionID(rawID); err != nil && !validResumeTitle(rawID) {
		return "", fmt.Errorf("invalid --resume session ID: %w", err)
	}
	return rawID, nil
}

func validResumeTitle(title string) bool {
	// Keep path-like strings and reserved filename candidates out of the
	// selector. Multiword titles are used only in the metadata lookup.
	return strings.Contains(title, " ") && !strings.HasPrefix(title, "-") &&
		!strings.ContainsAny(title, "/\\") && utf8.ValidString(title) &&
		utf8.RuneCountInString(strings.Join(strings.Fields(title), " ")) <= 200 &&
		!strings.ContainsFunc(title, unicode.IsControl)
}

func validateNewSessionSelection(rawID string, continueLast bool, resumeID string, fork bool) (string, error) {
	if fork && !continueLast && resumeID == "" {
		return "", fmt.Errorf("--fork-session requires --continue or --resume")
	}
	if rawID != "" && (continueLast || resumeID != "" || fork) {
		return "", fmt.Errorf("--session-id cannot be combined with --continue, --resume, or --fork-session")
	}
	if rawID == "" {
		return "", nil
	}
	if strings.TrimSpace(rawID) != rawID {
		return "", fmt.Errorf("invalid --session-id: leading or trailing whitespace is not allowed")
	}
	parsed, err := uuid.Parse(rawID)
	if err != nil || parsed.String() != rawID {
		return "", fmt.Errorf("invalid --session-id %q: must be a canonical UUID", rawID)
	}
	if err := chat.ValidateSessionID(rawID); err != nil {
		return "", fmt.Errorf("invalid --session-id: %w", err)
	}
	return rawID, nil
}

func validateSessionPersistenceFlags(disabled, continueLast bool, resumeID string, fork bool) error {
	if disabled && (continueLast || resumeID != "" || fork) {
		return fmt.Errorf("--no-session-persistence cannot be combined with --continue, --resume, or --fork-session")
	}
	return nil
}

func loadConfiguredConfig(path string) (*config.Config, error) {
	if strings.TrimSpace(path) == "" {
		return config.Load()
	}
	// Bind the whole process to this file before loading it. The setup wizard
	// and the "saved to <path>" messages resolve the config location on their
	// own; without this a first run with --config wrote the API key to the
	// DEFAULT config and then failed again on the explicit file that still had
	// no credentials.
	config.SetExplicitConfigPath(path)
	return config.LoadFrom(path)
}

func launchModelProvider(cfg *config.Config) string {
	return cfg.ModelProvider()
}

func applyRunConfigOverrides(
	cfg *config.Config,
	runtimeVersion, providerName, modelName, customBaseURL string,
	disableSessionPersistence bool,
) error {
	if cfg == nil {
		return fmt.Errorf("config is nil")
	}
	cfg.Version = runtimeVersion
	if contextWindow < 0 {
		return fmt.Errorf("--context-window must be a positive token count or 0 for the model default")
	}
	cfg.Context.RuntimeWindow = contextWindow
	if err := applyRuntimeOverrides(cfg, providerName, modelName); err != nil {
		return err
	}
	if err := applyRuntimeBaseURLOverride(cfg, customBaseURL); err != nil {
		return err
	}
	if disableSessionPersistence {
		// Runtime-only override: never Save the config. Disabling AutoLoad as
		// well keeps an interactive ephemeral run from restoring old history.
		cfg.Session.Enabled = false
		cfg.Session.AutoLoad = false
	}
	if err := applyBashIsolationOverrides(cfg, allowNetwork, requireSandbox, noSandbox); err != nil {
		return err
	}
	return nil
}

func applyBashIsolationOverrides(cfg *config.Config, network, required, disabled bool) error {
	if disabled && (required || cfg.Tools.Bash.RequireSandbox) {
		return fmt.Errorf("--no-sandbox conflicts with required sandbox enforcement")
	}
	if network {
		cfg.Tools.Bash.AllowNetwork = true
	}
	if required {
		cfg.Tools.Bash.RequireSandbox = true
		cfg.Tools.Bash.Sandbox = true
	}
	if disabled {
		cfg.Tools.Bash.Sandbox = false
	}
	return nil
}

// applyRuntimeEffortOverride changes the current process only; startup never
// persists CLI overrides. Reject unsupported models so the flag cannot lie.
func applyRuntimeEffortOverride(cfg *config.Config, effort string) error {
	if effort == "" {
		return nil
	}
	if cfg == nil {
		return fmt.Errorf("config is nil")
	}
	effort = strings.ToLower(strings.TrimSpace(effort))
	if effort == "" {
		return fmt.Errorf("--effort requires auto, low, high, or max")
	}
	if err := config.ValidateReasoningEffort(effort); err != nil {
		return err
	}
	if !config.SupportsReasoningEffort(cfg.ModelProvider(), cfg.Model.Name) {
		return fmt.Errorf("--effort requires an effort-capable model such as GLM-5.4 or Kimi K3.1 Pro (current model: %s)", cfg.Model.Name)
	}
	cfg.Model.ReasoningEffort = effort
	return nil
}

// applyBareRunConfig marks the in-memory config for runtime isolation. The
// builder/app enforce the overlay without mutating persisted feature fields,
// so a later /model or /settings save cannot accidentally disable the user's
// normal configuration.
func applyBareRunConfig(cfg *config.Config, enabled bool) {
	if cfg == nil || !enabled {
		return
	}
	cfg.Bare = true
}

type cliDebugFlags struct {
	debug        string
	debugSet     bool
	file         string
	debugFileSet bool
}

type resolvedCLIDebug struct {
	enabled bool
	path    string
	filter  string
	level   logging.Level
}

// normalizeOptionalDebugArgs gives Cobra's string flag the same optional
// separated value syntax as Claude Code: both `--debug` and
// `--debug "api,mcp"` work. A `--` delimiter remains authoritative.
func normalizeOptionalDebugArgs(args []string) []string {
	normalized := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			normalized = append(normalized, args[i:]...)
			break
		}
		if arg != "--debug" || i+1 >= len(args) ||
			args[i+1] == "--" || strings.HasPrefix(args[i+1], "-") {
			normalized = append(normalized, arg)
			continue
		}
		normalized = append(normalized, "--debug="+args[i+1])
		i++
	}
	return normalized
}

func resolveCLIDebug(flags cliDebugFlags) (resolvedCLIDebug, error) {
	enabled := flags.debugSet || flags.debugFileSet
	if !enabled {
		return resolvedCLIDebug{}, nil
	}

	filter := strings.TrimSpace(flags.debug)
	if filter == "" {
		filter = "*"
	}

	path := ""
	// pathIsDirectory marks a value that names a DIRECTORY to write into rather
	// than the log file itself.
	pathIsDirectory := false
	if flags.debugFileSet {
		path = strings.TrimSpace(flags.file)
		if path == "" {
			return resolvedCLIDebug{}, errors.New("--debug-file requires a non-empty path")
		}
	} else {
		path = strings.TrimSpace(os.Getenv("GOKIN_DEBUG_LOG_FILE"))
		if path == "" {
			// Claude-compatible environment alias. Like Claude Code, the
			// variable selects a destination but does not enable debug by
			// itself — and, as its name says, that destination is a DIRECTORY.
			// Treating it as a file made `--debug` fail outright for anyone who
			// already exports it for Claude Code.
			path = strings.TrimSpace(os.Getenv("CLAUDE_CODE_DEBUG_LOGS_DIR"))
			pathIsDirectory = path != ""
		}
	}
	if strings.ContainsRune(path, '\x00') {
		return resolvedCLIDebug{}, errors.New("debug log path contains NUL")
	}
	if strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return resolvedCLIDebug{}, fmt.Errorf("expand debug log path: %w", err)
		}
		path = filepath.Join(home, strings.TrimPrefix(path, "~/"))
	}
	if !pathIsDirectory && path != "" {
		// An explicit path that already exists as a directory is also a
		// destination directory, not a file to truncate.
		if info, err := os.Stat(path); err == nil && info.IsDir() {
			pathIsDirectory = true
		}
	}
	if path == "" || pathIsDirectory {
		directory := path
		if directory == "" {
			configDir, err := appcontext.GetConfigDir()
			if err != nil {
				return resolvedCLIDebug{}, fmt.Errorf("resolve default debug directory: %w", err)
			}
			directory = filepath.Join(configDir, "debug")
		}
		name := fmt.Sprintf("gokin-%s-%d.jsonl",
			time.Now().UTC().Format("20060102T150405.000000000Z"), os.Getpid())
		path = filepath.Join(directory, name)
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return resolvedCLIDebug{}, fmt.Errorf("resolve debug log path: %w", err)
	}

	levelName := strings.TrimSpace(os.Getenv("GOKIN_DEBUG_LOG_LEVEL"))
	if levelName == "" {
		levelName = strings.TrimSpace(os.Getenv("CLAUDE_CODE_DEBUG_LOG_LEVEL"))
	}
	if levelName == "" {
		levelName = "debug"
	}
	var level logging.Level
	switch strings.ToLower(levelName) {
	case "verbose", "debug":
		level = logging.LevelDebug
	case "info":
		level = logging.LevelInfo
	case "warn", "warning":
		level = logging.LevelWarn
	case "error":
		level = logging.LevelError
	default:
		return resolvedCLIDebug{}, fmt.Errorf(
			"invalid debug log level %q (want verbose, debug, info, warn, or error)",
			levelName)
	}

	return resolvedCLIDebug{
		enabled: true,
		path:    absolute,
		filter:  filter,
		level:   level,
	}, nil
}

func applyDebugRunConfig(cfg *config.Config, debug resolvedCLIDebug) {
	if cfg == nil || !debug.enabled {
		return
	}
	cfg.Debug = true
	cfg.DebugFile = debug.path
	cfg.DebugFilter = debug.filter
	cfg.DebugLevel = string(debug.level)
}

// configureBareEnvironment mirrors Claude Code's CLAUDE_CODE_SIMPLE signal
// for child processes launched through Bash. Restore it after this invocation
// so in-process command tests and embedders do not inherit global state.
func configureBareEnvironment(enabled bool) (func(), error) {
	if !enabled {
		return func() {}, nil
	}
	previous, existed := os.LookupEnv("CLAUDE_CODE_SIMPLE")
	if err := os.Setenv("CLAUDE_CODE_SIMPLE", "1"); err != nil {
		return nil, fmt.Errorf("set CLAUDE_CODE_SIMPLE for --bare: %w", err)
	}
	return func() {
		if existed {
			_ = os.Setenv("CLAUDE_CODE_SIMPLE", previous)
		} else {
			_ = os.Unsetenv("CLAUDE_CODE_SIMPLE")
		}
	}, nil
}

type resumableApplication interface {
	GetSession() *chat.Session
	SelectNewSessionID(sessionID string) error
	ResumeLastSession() error
	ResumeSession(sessionID string) error
	ForkLoadedSession(sessionID string) error
}

var errSessionIDInUse = errors.New("session ID is already in use")

func prepareSessionForRun(
	application resumableApplication,
	persistenceEnabled bool,
	exactID string,
	continueLast bool,
	requestedNewID string,
	fork bool,
	restore func(string) error,
) (*chat.SessionWriterLease, string, error) {
	if application == nil || application.GetSession() == nil {
		return nil, exactID, fmt.Errorf("session runtime is not initialized")
	}
	if (exactID != "" || continueLast) && !persistenceEnabled {
		return nil, exactID, fmt.Errorf("cannot resume: session persistence is disabled")
	}

	resuming := exactID != "" || continueLast
	if !resuming {
		selectedID := application.GetSession().GetID()
		if requestedNewID != "" {
			selectedID = requestedNewID
		}
		if !persistenceEnabled {
			if requestedNewID != "" {
				if err := application.SelectNewSessionID(selectedID); err != nil {
					return nil, selectedID, fmt.Errorf("select new session ID %q: %w", selectedID, err)
				}
			}
			return nil, selectedID, nil
		}
		lease, err := chat.AcquireSessionWriterLease(selectedID)
		if err != nil {
			return nil, selectedID, fmt.Errorf("acquire writer lease for session %q: %w", selectedID, err)
		}
		if requestedNewID != "" {
			if err := ensureSessionIDAvailable(selectedID); err != nil {
				_ = lease.Release()
				return nil, selectedID, err
			}
			if err := application.SelectNewSessionID(selectedID); err != nil {
				_ = lease.Release()
				return nil, selectedID, fmt.Errorf("select new session ID %q: %w", selectedID, err)
			}
		}
		return lease, selectedID, nil
	}

	selectedID := exactID
	if continueLast {
		// LoadLast selects the newest usable snapshot. No model/tool call can
		// occur here. After acquiring its exact ID below we reload that snapshot
		// under the lease, closing the selection/acquisition TOCTOU window.
		if err := application.ResumeLastSession(); err != nil {
			return nil, "", fmt.Errorf("continue last session: %w", err)
		}
		selectedID = application.GetSession().GetID()
	}
	sourceLease, err := chat.AcquireSessionWriterLease(selectedID)
	if err != nil {
		return nil, selectedID, fmt.Errorf("acquire writer lease for session %q: %w", selectedID, err)
	}

	if restore == nil {
		restore = application.ResumeSession
	}
	if err := restore(selectedID); err != nil {
		_ = sourceLease.Release()
		return nil, selectedID, fmt.Errorf("resume session %q: %w", selectedID, err)
	}
	if !fork {
		return sourceLease, selectedID, nil
	}

	forkLease, forkID, err := acquireFreshForkSessionLease()
	if err != nil {
		_ = sourceLease.Release()
		return nil, selectedID, err
	}
	if err := application.ForkLoadedSession(forkID); err != nil {
		_ = forkLease.Release()
		_ = sourceLease.Release()
		return nil, forkID, fmt.Errorf("fork resumed session %q: %w", selectedID, err)
	}
	if err := sourceLease.Release(); err != nil {
		logging.Warn("failed to release source session writer lease after fork",
			"source_session_id", selectedID,
			"session_id", forkID,
			"error", err)
	}
	return forkLease, forkID, nil
}

func ensureSessionIDAvailable(sessionID string) error {
	history, err := chat.NewHistoryManager()
	if err != nil {
		return fmt.Errorf("check session ID %q availability: %w", sessionID, err)
	}
	if _, err := history.LoadFull(sessionID); err == nil {
		return fmt.Errorf("%w: %q already has persisted state; use --resume instead", errSessionIDInUse, sessionID)
	} else if !errors.Is(err, os.ErrNotExist) {
		// Corrupt files, symlinks, directories, and unreadable entries all own
		// their pathname. Never "repair" them by overwriting from a new run.
		return fmt.Errorf("cannot safely establish availability of session ID %q: %w", sessionID, err)
	}
	return nil
}

func acquireFreshForkSessionLease() (*chat.SessionWriterLease, string, error) {
	const attempts = 8
	for range attempts {
		sessionID := uuid.NewString()
		lease, err := chat.AcquireSessionWriterLease(sessionID)
		if err != nil {
			if errors.Is(err, chat.ErrSessionWriterLeaseBusy) {
				continue
			}
			return nil, sessionID, fmt.Errorf("acquire writer lease for fork session %q: %w", sessionID, err)
		}
		if err := ensureSessionIDAvailable(sessionID); err != nil {
			_ = lease.Release()
			if errors.Is(err, errSessionIDInUse) {
				continue
			}
			return nil, sessionID, err
		}
		return lease, sessionID, nil
	}
	return nil, "", fmt.Errorf("could not allocate an unused fork session UUID after %d attempts", attempts)
}

func sessionPreparationErrorKind(err error, resuming bool) string {
	if loadKind, ok := chat.SessionLoadErrorKindOf(err); ok {
		return "session_" + string(loadKind)
	}
	if errors.Is(err, app.ErrSessionProviderMismatch) {
		return "session_provider_mismatch"
	}
	if errors.Is(err, chat.ErrSessionWriterLeaseBusy) {
		return "session_busy"
	}
	if !resuming {
		return "session_lease"
	}
	return "resume_failed"
}

func writeHeadlessFailure(w io.Writer, sessionID, kind string, failure error, timing ...lifecycle.Timing) error {
	if w == nil {
		return fmt.Errorf("write headless JSON failure: output is nil")
	}
	if failure == nil {
		return fmt.Errorf("write headless JSON failure: failure is nil")
	}
	if strings.TrimSpace(kind) == "" {
		kind = "startup"
	}
	result := app.HeadlessResult{
		Sandbox:           security.SandboxStatus{Status: "unavailable", Backend: "none", Network: "unknown", Reason: "bash policy was not initialized before startup failed"},
		Verification:      tools.VerificationSummary{Status: "not_run"},
		Incomplete:        true,
		PermissionDenials: []tools.PermissionDenial{},
		FilesChanged:      []string{},
		SchemaVersion:     app.HeadlessSchemaVersion,
		Type:              "result",
		Result:            "",
		SessionID:         sessionID,
		Status:            "error",
		Error: &app.HeadlessError{
			Kind:    kind,
			Message: failure.Error(),
		},
		Usage: app.HeadlessUsage{},
		Cost:  app.HeadlessCost{},
	}
	if len(timing) > 0 {
		result.Timing = timing[0]
	}
	if err := json.NewEncoder(w).Encode(result); err != nil {
		return fmt.Errorf("write headless JSON failure: %w", err)
	}
	return nil
}

// applyAddDirFlags resolves each --add-dir value, refuses ungrantable locations
// (filesystem root, system dirs, .git, secret dirs), and appends it to
// cfg.Tools.AllowedDirs IN MEMORY ONLY (never saved). The builder propagates
// AllowedDirs to every path-scoping tool and seeds the agent runner at boot, so
// these grants are live before the first prompt — interactive, headless, or eval.
func applyAddDirFlags(cfg *config.Config, dirs []string) ([]string, error) {
	var resolvedDirs []string
	for _, raw := range dirs {
		d := strings.TrimSpace(raw)
		if d == "" {
			continue
		}
		if d == "~" || strings.HasPrefix(d, "~/") {
			if home, err := os.UserHomeDir(); err == nil && home != "" {
				if d == "~" {
					d = home
				} else {
					d = filepath.Join(home, d[2:])
				}
			}
		}
		abs, err := filepath.Abs(d)
		if err != nil {
			return nil, fmt.Errorf("--add-dir %q: %w", raw, err)
		}
		info, statErr := os.Stat(abs)
		if statErr != nil {
			return nil, fmt.Errorf("--add-dir %q: %v", raw, statErr)
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("--add-dir %q: not a directory", raw)
		}
		if resolved, rErr := filepath.EvalSymlinks(abs); rErr == nil {
			abs = resolved
		}
		if err := security.IsGrantableDir(abs); err != nil {
			return nil, fmt.Errorf("--add-dir %q: %v", raw, err)
		}
		cfg.AddAllowedDir(abs) // dedups; in-memory only (no Save)
		resolvedDirs = append(resolvedDirs, abs)
	}
	return resolvedDirs, nil
}

func applyRuntimeOverrides(cfg *config.Config, providerOverride, modelOverride string) error {
	if cfg == nil {
		return fmt.Errorf("config is nil")
	}

	providerOverride = strings.ToLower(strings.TrimSpace(providerOverride))
	modelOverride = strings.TrimSpace(modelOverride)

	if providerOverride != "" {
		p := config.GetProvider(providerOverride)
		if p == nil {
			return fmt.Errorf("unknown provider %q (supported: %s)", providerOverride, strings.Join(config.ProviderNames(), ", "))
		}
		// Background respawns supply --provider to protect the history
		// boundary. Re-selecting the same backend must keep a saved model.
		// Ollama owns its local tags, even ones named like a hosted model.
		named := config.DetectKnownProviderFromModel(cfg.Model.Name)
		chosen := strings.TrimSpace(cfg.API.ActiveProvider)
		if chosen == "" && cfg.API.Backend != "glm" { // the older alias; glm is also its default
			chosen = strings.TrimSpace(cfg.API.Backend)
		}
		if modelOverride == "" && cfg.ModelProvider() == p.Name &&
			(p.Name == "ollama" || cfg.Model.Provider == p.Name || cfg.Model.Preset != "" || named == p.Name ||
				named == "" && strings.EqualFold(chosen, p.Name)) {
			cfg.ActivateProvider(p)
			return nil
		}
		cfg.SelectProvider(p)
	}

	if modelOverride == "" {
		return nil
	}

	// Infer a hosted provider from a full ID before changing the model. An
	// explicit --provider ollama owns its local tags, even "kimi-k2:latest".
	if providerOverride == "" && !(cfg.ModelProvider() == "ollama" && strings.Contains(modelOverride, ":")) {
		if detected := config.DetectKnownProviderFromModel(modelOverride); detected != "" {
			cfg.SelectProvider(config.GetProvider(detected))
		}
	}
	active := cfg.ModelProvider()
	if err := config.ValidateModelSelection(active, cfg.Model.Name, modelOverride); err != nil {
		return err
	}
	if strings.EqualFold(modelOverride, "haiku") {
		resolved, err := config.SmallFastModel(active, cfg.Model.Name)
		if err != nil {
			return err
		}
		modelOverride = resolved
	} else if active == "kimi" {
		modelOverride = config.KimiModelAlias(cfg.Model.Name, modelOverride)
	}
	cfg.Model.SelectName(modelOverride)
	return nil
}

func applyRuntimeBaseURLOverride(cfg *config.Config, raw string) error {
	if cfg == nil {
		return fmt.Errorf("config is nil")
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid --base-url: %w", err)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("invalid --base-url %q: must be an absolute http/https URL", raw)
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("invalid --base-url %q: credentials, query, and fragment are not allowed", raw)
	}
	u.Path = strings.TrimRight(u.Path, "/")
	cfg.Model.CustomBaseURL = u.String()
	return nil
}
