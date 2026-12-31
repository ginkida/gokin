package commands

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"gokin/internal/client"
	"gokin/internal/config"
)

type credentialConfigCommitter interface {
	CommitCredentialConfigSnapshot(cfg *config.Config) error
}

type currentConfigPersister interface {
	PersistCurrentConfig() error
}

func commitCredentialConfigSnapshot(app AppInterface, cfg *config.Config) error {
	if committer, ok := app.(credentialConfigCommitter); ok {
		return committer.CommitCredentialConfigSnapshot(cfg)
	}
	return cfg.Save()
}

func persistCurrentConfig(app AppInterface, fallback *config.Config) error {
	if persister, ok := app.(currentConfigPersister); ok {
		return persister.PersistCurrentConfig()
	}
	return fallback.Save()
}

// LoginCommand sets the API key.
// LoginKeyMarker is returned by /login when a provider is named but no key is
// given — it tells the app to open the masked key-entry modal (same
// result-prefix mechanism as PromptMarker / SettingsMarker). The provider name
// follows the prefix.
const LoginKeyMarker = "__loginkey:"

type LoginCommand struct {
	// ModelID is supplied by the masked picker only, never parsed from the key.
	ModelID string
	// Masked keeps even key fragments out of the interactive transcript.
	Masked bool
}

func (c *LoginCommand) Name() string        { return "login" }
func (c *LoginCommand) Description() string { return "Set API key for a provider" }
func (c *LoginCommand) Usage() string {
	return `/login                        - Show current status
/login glm                    - Enter a GLM key privately
/login deepseek               - Enter a DeepSeek key privately
/login kimi                   - Enter a Kimi Code key privately
`
}
func (c *LoginCommand) GetMetadata() CommandMetadata {
	return CommandMetadata{
		Category: CategoryAuthSetup,
		Icon:     "key",
		Priority: 0,
		HasArgs:  true,
		ArgHint:  "[" + strings.Join(config.KeyProviderNames(), "|") + "]",
	}
}

// ValidateLoginKey catches paste errors before closing the masked field.
// Never include the provided value in errors returned to the UI.
func ValidateLoginKey(key string) error {
	if lower := strings.ToLower(key); strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
		return fmt.Errorf("That looks like a URL. Open it and copy just the API key.")
	}
	if len(key) < 10 {
		return fmt.Errorf("Invalid API key format (too short).")
	}
	return nil
}

func (c *LoginCommand) Execute(ctx context.Context, args []string, app AppInterface) (string, error) {
	cfg := app.GetConfig()
	if cfg == nil {
		return "Failed to get configuration.", nil
	}

	// No args - show current status and usage
	if len(args) == 0 {
		return c.showStatus(cfg), nil
	}

	// Parse: /login <provider> <key>
	provider := strings.ToLower(args[0])

	// Validate provider via registry
	p := config.GetProvider(provider)
	if p == nil {
		var sb strings.Builder
		sb.WriteString("Unknown provider. Use one of these commands to enter a key privately.\n\n")
		for _, kp := range config.Providers {
			if !kp.KeyOptional {
				fmt.Fprintf(&sb, "  /login %s    - Set %s API key\n", kp.Name, kp.DisplayName)
			}
		}
		return sb.String(), nil
	}
	// OAuth-only providers — redirect to /oauth-login
	if p.KeyOptional && p.HasOAuth {
		return fmt.Sprintf("%s uses OAuth authentication.\n\nUse: /oauth-login %s", p.DisplayName, p.Name), nil
	}
	// Local-only providers (ollama)
	if p.KeyOptional {
		return fmt.Sprintf("%s does not require an API key.\n\nUse: /provider %s to switch.", p.DisplayName, p.Name), nil
	}

	// No key on the line — open the masked key-entry modal (the app turns this
	// marker into OpenKeyEntryMsg). The modal captures the key WITHOUT ever
	// sending it to the model (the old behavior: a key pasted on the next line
	// went through as a chat message). On submit the app re-invokes
	// `/login <provider> <key>`, so all the validation/apply below is reused.
	if len(args) < 2 {
		return LoginKeyMarker + provider, nil
	}

	// Multi-word keys are always paste errors — real API keys never contain
	// whitespace. If the user accidentally pasted two values, catch it here
	// so we don't silently save half of a split key.
	if len(args) > 2 {
		return fmt.Sprintf("Key looks wrong: %d whitespace-separated parts detected.\n\n"+
			"Real API keys don't contain spaces. Check what you pasted — "+
			"did you include a comment or accidentally paste twice?\n\n"+
			"Use /login %s to enter the key in the masked prompt.",
			len(args)-1, provider), nil
	}

	// Users paste keys from browser dashboards that often carry a trailing
	// newline, surrounding quotes, or stray whitespace. Strip those before
	// validating length — otherwise a perfectly good key fails silently and
	// the user gets 401 on first request.
	apiKey := sanitizePastedKey(args[1])

	if err := ValidateLoginKey(apiKey); err != nil {
		return err.Error(), nil
	}

	if c.ModelID != "" {
		target, ok := client.GetModelInfo(c.ModelID)
		if !ok || target.Provider != provider {
			return "", fmt.Errorf("selected model is unavailable for %s", provider)
		}
	}

	// Detect provider-switch BEFORE we overwrite cfg.API.ActiveProvider.
	// When the active provider changes, the in-memory session history
	// was built against the old provider's wire format (thinking-block
	// signatures, tool-use ID formats, cache-control shapes). Sending
	// that history to a new provider usually 400s — DeepSeek in
	// particular rejects with "content[].thinking must be passed back"
	// because it requires thinking blocks from prior assistant turns
	// but DeepSeek/GLM stores them differently.
	//
	// Read the RAW field (not GetActiveProvider) so first-time setup
	// (ActiveProvider=="" and Backend=="") doesn't masquerade as a
	// switch from the "glm" default — there's no real history on a
	// fresh install and a spurious clear would confuse the user.
	//
	// Clearing on switch is the same thing users would have had to do
	// manually via /clear. We do it automatically and surface it in
	// the success message so nothing happens silently.
	prevProvider := strings.TrimSpace(cfg.API.ActiveProvider)
	if prevProvider == "" {
		prevProvider = strings.TrimSpace(cfg.API.Backend)
	}
	providerSwitched := prevProvider != "" && prevProvider != provider

	// Set the key for the provider
	cfg.API.SetProviderKey(provider, apiKey)

	// Refreshing credentials must keep a previously chosen model.
	if cfg.ModelProvider() != provider || cfg.Model.Name == "" {
		cfg.SelectProvider(p)
	} else {
		cfg.ActivateProvider(p)
	}

	if c.ModelID != "" {
		cfg.Model.SelectName(c.ModelID)
		if preset, ok := config.ModelPresets[provider]; ok {
			cfg.Model.MaxOutputTokens = preset.MaxOutputTokens
		}
	}

	switchNote := ""
	if providerSwitched {
		// Establish the durable boundary before installing the replacement
		// provider. On a definite save failure this leaves both client and
		// history on the old provider instead of publishing a split state.
		if err := clearConversationChecked(app); err != nil {
			return "", fmt.Errorf("credentials/provider were not changed because the old conversation could not be cleared safely: %w", err)
		}
		switchNote = fmt.Sprintf("\n  Session cleared: switched from %s (history format differs across providers).", prevProvider)
	}

	// Save config
	if err := app.ApplyConfig(cfg); err != nil {
		if providerSwitched {
			return fmt.Sprintf("Failed to change provider after the session was cleared safely: %v", err), nil
		}
		return fmt.Sprintf("Failed to save: %v", err), nil
	}

	// Confirm the key actually persisted. ApplyConfig's internal Save swallows
	// write errors ("continue anyway"), so without this re-save /login would
	// report "✓ saved" even when the config dir is unwritable/ephemeral —
	// exactly the "it doesn't remember my key, I have to re-enter it" symptom.
	// Re-saving is idempotent; here we surface the error honestly with the path.
	if err := persistCurrentConfig(app, cfg); err != nil {
		return fmt.Sprintf(`⚠ %s key is active for THIS session, but it could NOT be saved to:
  %s
  Error: %v

You'll be asked for it again next launch. Likely causes:
  • the config directory isn't writable (check permissions / disk space)
  • a fresh/ephemeral or read-only filesystem each run (container, sandbox)
  • XDG_CONFIG_HOME set differently between runs
Fix that path so it's writable and stable, then run /login again.`,
			p.DisplayName, prettyHomePath(config.GetConfigPath()), err), nil
	}

	if c.Masked {
		message := fmt.Sprintf("✓ %s API key saved · %s", p.DisplayName, cfg.Model.Name)
		if providerSwitched {
			message += " · session cleared"
		}
		return message, nil
	}

	return fmt.Sprintf(`✓ %s API key saved (%s)

  Active provider: %s
  Model:           %s
  Config:          %s%s

Try sending a message to verify it works, or use /provider to switch.`,
		p.DisplayName, maskKey(apiKey), p.DisplayName, cfg.Model.Name, prettyHomePath(config.GetConfigPath()), switchNote), nil
}

func (c *LoginCommand) showStatus(cfg *config.Config) string {
	var sb strings.Builder

	sb.WriteString("API Key Status:\n\n")

	activeProvider := cfg.API.GetActiveProvider()

	for _, p := range config.Providers {
		if p.KeyOptional && !p.HasOAuth {
			continue // Skip ollama (no key needed). OAuth-only branch is
			// historical; no current provider uses OAuth since v0.65.
		}
		marker := "  "
		if activeProvider == p.Name {
			marker = "> "
		}
		status := "not configured"
		if p.HasOAuth && cfg.API.HasOAuthToken(p.Name) {
			status = "OAuth (configured)"
		} else if key := p.GetKey(&cfg.API); key != "" {
			status = "configured " + maskKey(key)
		} else if legacy := cfg.API.LegacyKeyFor(p.Name); legacy != "" {
			status = "configured " + maskKey(legacy)
		}
		fmt.Fprintf(&sb, "%s%s: %s\n", marker, p.DisplayName, status)
		if status == "not configured" && p.SetupKeyURL != "" {
			fmt.Fprintf(&sb, "    get a key: %s\n", p.SetupKeyURL)
		}
	}

	fmt.Fprintf(&sb, "\nActive: %s\n", activeProvider)
	fmt.Fprintf(&sb, "Model:  %s\n", cfg.Model.Name)

	sb.WriteString("\nCommands:\n")
	for _, p := range config.Providers {
		if !p.KeyOptional && !p.HasOAuth {
			fmt.Fprintf(&sb, "  /login %s%s- Set %s API key privately\n", p.Name, padSpaces(12-len(p.Name)), p.DisplayName)
		}
	}
	for _, p := range config.Providers {
		if p.HasOAuth {
			fmt.Fprintf(&sb, "  /oauth-login %s%s- Login via %s\n", p.Name, padSpaces(9-len(p.Name)), p.DisplayName)
		}
	}
	sb.WriteString("  /provider              - Switch provider\n")
	sb.WriteString("  /model                 - Switch model\n")

	return sb.String()
}

// maskKey masks an API key for display (shows first 4 and last 4 chars).
func maskKey(key string) string {
	if len(key) <= 8 {
		return "****"
	}
	return key[:4] + "..." + key[len(key)-4:]
}

// LogoutCommand removes saved credentials.
type LogoutCommand struct{}

func (c *LogoutCommand) Name() string { return "logout" }
func (c *LogoutCommand) Description() string {
	return "Remove API key"
}
func (c *LogoutCommand) Usage() string {
	var sb strings.Builder
	sb.WriteString("/logout            - Remove active provider credentials\n")
	for _, p := range config.Providers {
		fmt.Fprintf(&sb, "/logout %-10s - Remove %s credentials\n", p.Name, p.DisplayName)
	}
	sb.WriteString("/logout all        - Preview what will be wiped (dry-run)\n")
	sb.WriteString("/logout all --force - Remove all credentials (irreversible)")
	return sb.String()
}
func (c *LogoutCommand) GetMetadata() CommandMetadata {
	return CommandMetadata{
		Category: CategoryAuthSetup,
		Icon:     "logout",
		Priority: 10,
		HasArgs:  true,
		ArgHint:  "[" + strings.Join(config.AllProviderNames(), "|") + "] [--force]",
	}
}

func (c *LogoutCommand) Execute(ctx context.Context, args []string, app AppInterface) (string, error) {
	target, force, argErr := parseOptionalTargetAndFlag(args, "--force", "/logout [provider|all] [--force]")
	if argErr != "" {
		return argErr, nil
	}
	target = strings.ToLower(target)
	if force && target != "all" {
		return "Option --force is only valid with /logout all --force. No credentials were removed.", nil
	}

	cfg := app.GetConfig()
	if cfg == nil {
		return "Failed to get configuration.", nil
	}

	if target == "" {
		// Remove active provider key
		target = cfg.API.GetActiveProvider()
	}

	currentProvider := cfg.API.GetActiveProvider()

	if target == "all" {
		// Destructive: nukes every saved provider key. Require --force
		// after a preview so the user sees what's about to disappear.
		// Single-provider /logout (e.g. /logout glm) doesn't require
		// confirmation — the user named the specific target so they
		// know what's being removed.
		if !force {
			var configured []string
			legacyListed := false
			for _, p := range config.Providers {
				legacy := cfg.API.LegacyKeyFor(p.Name) != ""
				legacyListed = legacyListed || legacy
				if legacy || p.GetKey(&cfg.API) != "" {
					configured = append(configured, p.DisplayName)
				}
			}
			if cfg.API.APIKey != "" && !legacyListed {
				configured = append(configured, "(legacy GOKIN_API_KEY)")
			}
			if len(configured) == 0 {
				return "No credentials to remove.", nil
			}
			return fmt.Sprintf("/logout all will remove credentials for:\n  - %s\n\nRe-run with `/logout all --force` to confirm.",
				strings.Join(configured, "\n  - ")), nil
		}
		cfg.API.ForgetAllKeys()
	} else if config.GetProvider(target) != nil {
		cfg.API.ForgetProviderKey(target)
	} else {
		return fmt.Sprintf("Unknown provider: %s\n\nUsage: /logout [%s]", target, strings.Join(config.AllProviderNames(), "|")), nil
	}

	// Collect available providers with keys or OAuth tokens
	var availableProviders []string
	for _, p := range config.Providers {
		if p.GetKey(&cfg.API) != "" || cfg.API.LegacyKeyFor(p.Name) != "" {
			availableProviders = append(availableProviders, p.Name)
		} else if p.HasOAuth && cfg.API.HasOAuthToken(p.Name) {
			availableProviders = append(availableProviders, p.Name)
		} else if p.Name == "ollama" && cfg.API.OllamaBaseURL != "" {
			availableProviders = append(availableProviders, p.Name)
		}
	}

	// If the active provider was removed and another configured provider is
	// available, stage the final provider now. This keeps logout + auto-switch
	// to one config publication; the old two-apply flow briefly exposed a
	// credential-stripped old provider before publishing the replacement.
	autoSwitchProvider := ""
	if (target == currentProvider || target == "all") && len(availableProviders) > 0 {
		autoSwitchProvider = availableProviders[0]
		cfg.SelectProvider(config.GetProvider(autoSwitchProvider))
		var clearErr error
		if runtime, ok := app.(interface {
			ClearConversationForSessionEnd(context.Context, string) error
		}); ok {
			clearErr = runtime.ClearConversationForSessionEnd(ctx, "logout")
		} else {
			clearErr = clearConversationChecked(app)
		}
		if err := clearErr; err != nil {
			return "", fmt.Errorf("credentials/provider were not changed because the old conversation could not be cleared safely: %w", err)
		}
	}

	// Apply config to reinitialize the client (drops the old client from memory).
	applyFailed := false
	if err := app.ApplyConfig(cfg); err != nil {
		if autoSwitchProvider != "" {
			return fmt.Sprintf("Failed to remove credentials and auto-switch after the session was cleared safely: %v", err), nil
		}
		applyFailed = true
		// ApplyConfig may fail if no credentials remain.
		// Commit the credential section explicitly so the authoritative App
		// snapshot and disk cannot resurrect the removed secret later.
		if saveErr := commitCredentialConfigSnapshot(app, cfg); saveErr != nil {
			return fmt.Sprintf("Failed to save: %v", saveErr), nil
		}
	}
	if !applyFailed {
		// ApplyConfig intentionally keeps a valid runtime configuration live when
		// its first disk write fails. That is acceptable for ordinary settings but
		// not for credential deletion: reporting success while the secret remains
		// on disk makes it silently return next launch. Re-save the authoritative
		// App snapshot under its config lock; do not republish the caller-owned cfg.
		if persistErr := persistCurrentConfig(app, cfg); persistErr != nil {
			return fmt.Sprintf(`⚠ Credentials were removed for THIS session, but the change could NOT be saved to:
  %s
  Error: %v

The removed credential may return next launch. Fix the config path permissions or disk space, then run /logout again.`,
				prettyHomePath(config.GetConfigPath()), persistErr), nil
		}
	}

	if autoSwitchProvider == "" && (target == currentProvider || target == "all") {
		if runtime, ok := app.(interface{ EndSessionHooks(context.Context, string) }); ok {
			runtime.EndSessionHooks(ctx, "logout")
		}
	}
	var result strings.Builder
	targetP := config.GetProvider(target)
	displayTarget := target
	if targetP != nil {
		displayTarget = targetP.DisplayName
	}
	if target == "all" {
		result.WriteString("✓ All credentials removed.\n")
	} else if targetP != nil && targetP.HasOAuth {
		fmt.Fprintf(&result, "✓ %s credentials removed.\n", displayTarget)
	} else {
		fmt.Fprintf(&result, "✓ %s API key removed.\n", displayTarget)
	}
	if applyFailed {
		result.WriteString("⚠ Client could not be re-initialized (no valid credentials remain).\n")
	}

	// Build response based on available providers
	if len(availableProviders) == 0 {
		result.WriteString("\n━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━\n")
		result.WriteString("No API keys configured.\n\n")
		result.WriteString("Choose AI provider:\n")
		for _, lp := range config.Providers {
			command := "/login"
			if lp.KeyOptional {
				command = "/provider"
			}
			fmt.Fprintf(&result, "  %s %s%s- %s\n", command, lp.Name, padSpaces(12-len(lp.Name)), lp.DisplayName)
		}
	} else if target == currentProvider || target == "all" {
		// Active provider was removed, need to switch
		result.WriteString("\n━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━\n")
		result.WriteString("Choose AI provider:\n\n")

		for i, provider := range availableProviders {
			marker := "  "
			if i == 0 {
				marker = "→ "
			}
			fmt.Fprintf(&result, "%s/provider %s\n", marker, provider)
		}

		// The provider was already selected and applied above as part of the
		// single logout transaction.
		if autoSwitchProvider != "" {
			fmt.Fprintf(&result, "\n✓ Auto-switched to %s — session cleared (history format differs across providers)\n", autoSwitchProvider)
		}
	}

	return result.String(), nil
}

// ProviderCommand switches between providers.
type ProviderCommand struct{}

func (c *ProviderCommand) Name() string        { return "provider" }
func (c *ProviderCommand) Description() string { return "Switch AI provider" }
func (c *ProviderCommand) Usage() string {
	var sb strings.Builder
	sb.WriteString("/provider            - Show current provider\n")
	sb.WriteString("/provider ollama <tag> - Verify and select an installed Ollama model\n")
	for _, p := range config.Providers {
		fmt.Fprintf(&sb, "/provider %-10s - Switch to %s\n", p.Name, p.DisplayName)
	}
	return sb.String()
}
func (c *ProviderCommand) GetMetadata() CommandMetadata {
	return CommandMetadata{
		Category: CategoryAuthSetup,
		Icon:     "provider",
		Priority: 20,
		HasArgs:  true,
		ArgHint:  "[" + strings.Join(config.ProviderNames(), "|") + "]",
	}
}

func (c *ProviderCommand) Execute(ctx context.Context, args []string, app AppInterface) (string, error) {
	cfg := app.GetConfig()
	if cfg == nil {
		return "Failed to get configuration.", nil
	}

	currentProvider := cfg.API.GetActiveProvider()

	// No args - show current status
	if len(args) == 0 {
		var sb strings.Builder
		sb.WriteString("AI Providers:\n\n")

		for _, p := range config.Providers {
			marker := "  "
			if p.Name == currentProvider {
				marker = "→ "
			}

			status := "not configured — `/provider " + p.Name + "` will ask for the key"
			if p.HasOAuth && cfg.API.HasOAuthToken(p.Name) {
				status = "OAuth (configured)"
			} else if key := p.GetKey(&cfg.API); key != "" {
				status = "✓ ready"
			} else if cfg.API.LegacyKeyFor(p.Name) != "" {
				status = "✓ ready"
			} else if p.KeyOptional && !p.HasOAuth {
				status = "available (no key required)"
			}

			fmt.Fprintf(&sb, "%s%-10s %-16s %s\n", marker, p.Name, p.DisplayName, status)
		}

		fmt.Fprintf(&sb, "\nCurrent: %s (%s)\n", currentProvider, cfg.Model.Name)
		sb.WriteString("\nUsage: /provider <name>  — switches (asks for the key if missing)\n")
		pickerKey := "Ctrl+K"
		if claudeKeyboard(app) {
			pickerKey = "Alt+P"
		}
		fmt.Fprintf(&sb, "       /model <name>     — switch model (%s for the picker)", pickerKey)

		return sb.String(), nil
	}

	// Switch provider
	newProvider := strings.ToLower(args[0])

	p := config.GetProvider(newProvider)
	if p == nil {
		return fmt.Sprintf("Unknown provider: %s\n\nAvailable: %s", newProvider, strings.Join(config.ProviderNames(), ", ")), nil
	}

	var installedTag string
	if len(args) > 1 {
		if newProvider != "ollama" || len(args) != 2 || config.ValidateModelSelection("ollama", "", args[1]) != nil {
			return "Usage: /provider <name> or /provider ollama <installed-tag>", nil
		}
		installedTag = args[1]
	}

	if newProvider == currentProvider && installedTag == "" {
		// Dead-end "Already using X" surprised users who ran `/provider X`
		// expecting it to recover from a stuck session (a common mental
		// model: "switch TO X even though I'm on X, fresh start"). Surface
		// the escape hatches they actually want — /clear to reset, /provider
		// to inspect, /login <other> to change provider.
		return fmt.Sprintf("Already using %s (%s).\n\n"+
			"  /clear              — reset conversation (keeps config)\n"+
			"  /provider           — show all providers\n"+
			"  /login <other>      — switch to a different provider",
			newProvider, cfg.Model.Name), nil
	}

	// Check if provider has credentials
	if p.KeyOptional && p.HasOAuth && !cfg.API.HasOAuthToken(newProvider) {
		return fmt.Sprintf("%s requires OAuth login.\n\nUse: /oauth-login %s", p.DisplayName, newProvider), nil
	}
	if !p.KeyOptional && !cfg.API.HasProvider(newProvider) {
		// One-flow switch (v0.100.105): open the masked key-entry directly
		// instead of a dead-end "run /login NAME" hint. On submit the modal
		// re-invokes /login <provider> <key>, which saves the key AND
		// completes the switch (login sets ActiveProvider + the provider's
		// default model + clears the cross-provider session) — so typing
		// /provider deepseek with no key configured becomes ONE flow, not two
		// commands.
		return LoginKeyMarker + newProvider, nil
	}

	// Recheck the exact local tag before clearing history. A tag can disappear
	// after browsing, or share its name with a model from a hosted provider.
	cfg = cfg.Clone()
	if newProvider != currentProvider {
		cfg.SelectProvider(p)
	}
	if installedTag != "" {
		tags, err := client.InstalledOllamaModels(ctx, cfg)
		if err != nil {
			return "Couldn't reach Ollama to verify the selection. Current conversation kept.", nil
		}
		if !slices.Contains(tags, installedTag) {
			return "Model no longer listed by Ollama. Reopen /model to refresh. Current conversation kept.", nil
		}
		cfg.Model.SelectName(installedTag)
		if newProvider == currentProvider {
			if err := app.ApplyConfig(cfg); err != nil {
				return fmt.Sprintf("Failed to switch Ollama model: %v", err), nil
			}
			return fmt.Sprintf("Switched to %s on Ollama", installedTag), nil
		}
	}

	// Apply MaxOutputTokens from preset if available for the new provider
	if preset, ok := config.ModelPresets[newProvider]; ok {
		cfg.Model.MaxOutputTokens = preset.MaxOutputTokens
	}

	// Persist the old conversation's terminal boundary before publishing the
	// new provider. A failed clear therefore leaves a coherent old-provider
	// state; a failed apply leaves only a harmless, explicitly reported clear.
	if err := clearConversationChecked(app); err != nil {
		return "", fmt.Errorf("provider was not switched because the old conversation could not be cleared safely: %w", err)
	}

	if err := app.ApplyConfig(cfg); err != nil {
		return fmt.Sprintf("Failed to switch provider after the session was cleared safely: %v", err), nil
	}

	return fmt.Sprintf("✓ Switched to %s (%s) — session cleared", newProvider, cfg.Model.Name), nil
}

// StatusCommand shows current configuration status.
type StatusCommand struct{}

func (c *StatusCommand) Name() string        { return "status" }
func (c *StatusCommand) Description() string { return "Show configuration status" }
func (c *StatusCommand) Usage() string       { return "/status" }
func (c *StatusCommand) GetMetadata() CommandMetadata {
	return CommandMetadata{
		Category: CategoryAuthSetup,
		Icon:     "status",
		Priority: 30,
	}
}

func (c *StatusCommand) Execute(ctx context.Context, args []string, app AppInterface) (string, error) {
	cfg := app.GetConfig()
	if cfg == nil {
		return "Failed to get configuration.", nil
	}

	var sb strings.Builder

	sb.WriteString("Configuration Status\n")
	sb.WriteString("====================\n\n")

	// Provider & Model
	provider := cfg.API.GetActiveProvider()
	fmt.Fprintf(&sb, "Provider: %s\n", provider)
	fmt.Fprintf(&sb, "Model:    %s\n\n", cfg.Model.Name)

	// API Keys
	sb.WriteString("API Keys:\n")

	for _, p := range config.Providers {
		if p.KeyOptional && !p.HasOAuth {
			continue
		}
		status := "not set"
		if p.HasOAuth && cfg.API.HasOAuthToken(p.Name) {
			status = "OAuth (configured)"
		} else if key := p.GetKey(&cfg.API); key != "" {
			status = maskKey(key)
		} else if legacy := cfg.API.LegacyKeyFor(p.Name); legacy != "" {
			status = maskKey(legacy)
		}
		fmt.Fprintf(&sb, "  %s: %s\n", p.DisplayName, status)
	}

	// Working directory and version. Paths collapse $HOME to "~" so a
	// nested project doesn't push the rest of the line off-screen.
	fmt.Fprintf(&sb, "\nWorkDir: %s\n", prettyHomePath(app.GetWorkDir()))
	fmt.Fprintf(&sb, "Config:  %s\n", prettyHomePath(config.GetConfigPath()))
	if v := app.GetVersion(); v != "" {
		fmt.Fprintf(&sb, "Version: %s\n", v)
	}

	// Granted directories beyond the workspace (session + persisted), if any.
	if dirs := app.ListAllowedDirs(); len(dirs) > 0 {
		sb.WriteString("\nGranted directories:\n")
		for _, d := range dirs {
			fmt.Fprintf(&sb, "  - %s\n", prettyHomePath(d))
		}
	}

	return sb.String(), nil
}

func padSpaces(n int) string {
	if n <= 0 {
		return " "
	}
	return strings.Repeat(" ", n)
}

// sanitizePastedKey normalizes a key that a user pasted into the TUI. It
// removes leading/trailing whitespace (incl. \n, \r, \t) and a matching pair
// of wrapping single or double quotes — both common artifacts when copying
// keys from a browser console or a shell export statement like
// `export GOKIN_DEEPSEEK_KEY="sk-deepseek-..."`.
//
// Conservative: only strips a matching pair of quotes, never partial ones.
func sanitizePastedKey(raw string) string {
	s := strings.TrimSpace(raw)
	if len(s) >= 2 {
		first, last := s[0], s[len(s)-1]
		if (first == '"' && last == '"') || (first == '\'' && last == '\'') {
			s = strings.TrimSpace(s[1 : len(s)-1])
		}
	}
	return s
}
