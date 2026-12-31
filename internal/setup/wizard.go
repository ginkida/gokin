package setup

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"gokin/internal/client"
	"gokin/internal/config"
	"gokin/internal/security"

	"github.com/charmbracelet/x/ansi"
	"github.com/ollama/ollama/api"
	"golang.org/x/term"
	"gopkg.in/yaml.v3"
)

// ANSI color codes for enhanced output
const (
	colorReset  = "\033[0m"
	colorRed    = "\033[31m"
	colorGreen  = "\033[32m"
	colorYellow = "\033[33m"
	colorCyan   = "\033[36m"
	colorBold   = "\033[1m"
)

const welcomeMessage = "\n  %sGokin%s   %sSetup%s\n"

// Use the same plain output for redirected setup logs and NO_COLOR terminals.
func wizardPrintf(pattern string, args ...any) {
	s := fmt.Sprintf(pattern, args...)
	if os.Getenv("NO_COLOR") != "" || os.Getenv("TERM") == "dumb" || !term.IsTerminal(int(os.Stdout.Fd())) {
		s = ansi.Strip(s)
	}
	fmt.Print(s)
}

var spinnerFrames = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

type setupChoice struct {
	Action string
	Title  string
	Lines  []string
}

func buildSetupChoices() []setupChoice {
	var choices []setupChoice
	for _, p := range config.Providers {
		choice := setupChoice{Action: "api:" + p.Name, Title: p.DisplayName}
		var detail string
		switch p.Name {
		case "glm":
			choice.Title = "GLM Coding Plan (recommended)"
			detail = "Z.ai · GLM-5.4 and GLM-5.3 Flash"
		case "deepseek":
			detail = "DeepSeek V4 Pro and Flash"
		case "kimi":
			choice.Title = "Kimi Code subscription"
			detail = "K3.2 Flash · K3.1 Pro · K3.1 Pro Highspeed"
		case "ollama":
			choice.Action, choice.Title = p.Name, "Ollama"
			detail = "Installed models, a custom server or Ollama Cloud"
		}
		choice.Lines = []string{detail}
		choices = append(choices, choice)
	}
	return choices
}

// detectEnvAPIKeys checks for API key environment variables and returns the first found.
// Returns (envVarName, backend, apiKey) or empty strings if none found.
//
// Legacy GOKIN_API_KEY was routed to the Gemini backend in pre-v0.65 builds.
// Gemini was removed in v0.65.0, so that code path is gone — a user with only
// GOKIN_API_KEY set will fall through to the provider-picker menu, which is
// the right outcome (we don't know which provider that key belongs to).
func detectEnvAPIKeys(provider string) (string, string, string) {
	// Check provider-specific env vars via registry
	for _, p := range config.Providers {
		if p.KeyOptional || provider != "" && provider != p.Name {
			continue
		}
		for _, envVar := range p.EnvVars {
			if key := os.Getenv(envVar); key != "" {
				return envVar, p.Name, key
			}
		}
	}
	return "", "", ""
}

// RunSetupWizard runs the interactive first-time setup wizard.
func RunSetupWizard() error { return RunSetupWizardFor("", "") }

// RunSetupWizardFor honors a CLI selection before looking for credentials.
// A different provider's key must never preempt the requested setup.
func RunSetupWizardFor(provider, model string) error {
	return runSetupWizard(bufio.NewReader(os.Stdin), provider, model)
}

func runSetupWizard(reader *bufio.Reader, provider, model string) error {
	provider = strings.ToLower(strings.TrimSpace(provider))
	model = strings.TrimSpace(model)
	if provider == "" && model != "" {
		provider = config.DetectKnownProviderFromModel(model)
	}
	if provider != "" && config.GetProvider(provider) == nil {
		return fmt.Errorf("unknown provider %q (supported: %s)", provider, strings.Join(config.ProviderNames(), ", "))
	}
	if provider != "ollama" && model != "" {
		resolved, err := config.ResolveModelAlias(provider, "", model)
		if err != nil {
			return err
		}
		info, ok := client.GetModelInfo(strings.ToLower(resolved))
		if !ok || info.Provider != provider {
			return fmt.Errorf("select a model from gokin models before setup, got %q", model)
		}
		model = info.ID
	}
	wizardPrintf(welcomeMessage, colorBold, colorReset, colorCyan, colorReset)
	if model != "" {
		if err := config.ValidateModelSelection(provider, "", model); err != nil {
			return err
		}
		display, _, _ := strings.Cut(config.GetProvider(provider).DisplayName, " (")
		wizardPrintf("  %s  ·  %s\n", display, model)
		if provider == "kimi" && model == config.KimiProModel {
			kimiPlanHint(os.Stdout)
		}
	}

	// Check for existing env var API keys
	if envVar, backend, apiKey := detectEnvAPIKeys(provider); envVar != "" {
		wizardPrintf("\n%s✓ Found %s in environment.%s\n", colorGreen, envVar, colorReset)
		wizardPrintf("%sUse it for setup? [Y/n]:%s ", colorCyan, colorReset)

		answer, err := reader.ReadString('\n')
		if err != nil {
			return fmt.Errorf("error reading input: %w", err)
		}

		answer = strings.TrimSpace(strings.ToLower(answer))
		if answer == "" || answer == "y" || answer == "yes" {
			ve := runValidation(backend, apiKey)
			proceed := true
			switch {
			case ve == nil:
				// ok
			case ve.Kind == ValidationBadKey:
				wizardPrintf("\n%s✗ Key validation failed: %s%s\n", colorRed, ve.Error(), colorReset)
				wizardPrintf("%sContinuing with manual setup...%s\n\n", colorYellow, colorReset)
				proceed = false
			default:
				if !promptSaveDespiteValidation(reader, ve) {
					proceed = false
				}
			}
			if proceed {
				selected, err := chooseHostedModel(reader, os.Stdout, config.GetProvider(backend), model)
				if err != nil {
					return err
				}
				configPath, err := config.SaveModelSelection("", backend, selected, nil)
				if err != nil {
					return err
				}
				wizardPrintf("\n%s✓ Selected %s using %s.%s\n", colorGreen, selected, envVar, colorReset)
				wizardPrintf("  Keep %s set for future runs. Its value was not saved.\n", envVar)
				wizardPrintf("  %sConfig:%s %s\n", colorYellow, colorReset, configPath)
				showNextSteps()
				return nil
			}
		}
	}

	if provider == "ollama" {
		return setupOllama(reader, model)
	}
	if provider != "" {
		return setupAPIKey(reader, provider, model)
	}
	choices := buildSetupChoices()
	wizardPrintf("\n  %sChoose a provider%s\n\n", colorBold, colorReset)
	for i, ch := range choices {
		wizardPrintf("  %s%d%s   %s%s%s\n", colorCyan, i+1, colorReset, colorBold, ch.Title, colorReset)
		for _, line := range ch.Lines {
			wizardPrintf("      %s\n", line)
		}
		fmt.Println()
	}
	for {
		wizardPrintf("  %sProvider%s (1-%d or name): ", colorCyan, colorReset, len(choices))
		choice, err := reader.ReadString('\n')
		if err != nil {
			return fmt.Errorf("error reading input: %w", err)
		}

		choice = strings.ToLower(strings.TrimSpace(choice))
		idx, err := strconv.Atoi(choice)
		if err != nil {
			idx = 1 + slices.IndexFunc(choices, func(c setupChoice) bool {
				return strings.TrimPrefix(c.Action, "api:") == choice
			})
		}
		if idx < 1 || idx > len(choices) {
			wizardPrintf("  Choose %s or enter a number from 1 to %d.\n",
				strings.Join(config.ProviderNames(), ", "), len(choices))
			continue
		}

		selected := choices[idx-1]
		switch {
		case selected.Action == "ollama":
			return setupOllama(reader, "")
		case strings.HasPrefix(selected.Action, "api:"):
			return setupAPIKey(reader, strings.TrimPrefix(selected.Action, "api:"), "")
		default:
			return fmt.Errorf("unsupported setup action: %s", selected.Action)
		}
	}
}

// isStdinTerminal reports whether stdin is an interactive terminal. A
// package var (not a direct term.IsTerminal(os.Stdin.Fd()) call at each use
// site) so tests can force it — a raw check would reflect the TEST
// PROCESS's real stdin, not whatever fake reader a test injects into
// readSecretLine's `reader` parameter, so a test run from an interactive
// terminal would block on real stdin instead of using its injected input.
var isStdinTerminal = func() bool {
	return term.IsTerminal(int(os.Stdin.Fd()))
}

// readSecretLine reads one line of sensitive input (an API key) without
// echoing it to the terminal, matching the masked-entry discipline the
// in-app /login flow already uses (StateAPIKeyEntry). Setup is the FIRST
// place most users type a real API key, and until this fix every character
// was echoed in cleartext — landing in scrollback, tmux/screen
// capture-pane, script(1) session logs, or a screen share.
//
// term.ReadPassword reads directly from the raw fd, bypassing reader's
// internal buffer — if reader had ALREADY buffered bytes from stdin (e.g. a
// multi-line paste ahead of a prompt), switching straight to ReadPassword
// would silently lose them. Drain whatever's already buffered first (it was
// echoed to the terminal already, in cooked mode, before this call — there
// is nothing left to protect there), then read the rest masked.
//
// Falls back to a plain read when stdin isn't a terminal (piped input in
// tests, or a non-interactive invocation) — ReadPassword requires a real
// TTY and would fail otherwise.
func readSecretLine(reader *bufio.Reader) (string, error) {
	if !isStdinTerminal() {
		line, err := reader.ReadString('\n')
		if err != nil {
			return "", fmt.Errorf("failed to read input: %w", err)
		}
		return strings.TrimSpace(line), nil
	}

	var prefix []byte
	for reader.Buffered() > 0 {
		b, err := reader.ReadByte()
		if err != nil {
			break
		}
		if b == '\n' {
			return strings.TrimSpace(string(prefix)), nil
		}
		prefix = append(prefix, b)
	}

	keyBytes, err := term.ReadPassword(int(os.Stdin.Fd()))
	fmt.Println() // ReadPassword doesn't echo the newline the user pressed
	if err != nil {
		return "", fmt.Errorf("failed to read input: %w", err)
	}
	return strings.TrimSpace(string(prefix) + string(keyBytes)), nil
}

func setupAPIKey(reader *bufio.Reader, backend, preferred string) error {
	p := config.GetProvider(backend)
	if p == nil {
		return fmt.Errorf("unsupported provider: %s", backend)
	}
	keyType := p.DisplayName
	keyURL := p.SetupKeyURL

	wizardPrintf("\n  %s%s%s   %s\n", colorBold, keyType, colorReset, keyURL)
	wizardPrintf("  %sAPI key%s (hidden): ", colorCyan, colorReset)

	apiKey, err := readSecretLine(reader)
	if err != nil {
		return err
	}

	if len(apiKey) < 10 {
		return fmt.Errorf("invalid API key format (too short)")
	}

	ve := runValidation(backend, apiKey)
	switch {
	case ve == nil:
		// validated
	case ve.Kind == ValidationBadKey:
		wizardPrintf("\n%s✗ The %s server rejected this key (HTTP %d).%s\n",
			colorRed, p.DisplayName, ve.StatusCode, colorReset)
		if p.SetupKeyURL != "" {
			wizardPrintf("  Make sure you copied the full key from %s%s%s\n", colorBold, p.SetupKeyURL, colorReset)
		}
		wizardPrintf("  Then run %sgokin --setup%s to try again.\n", colorBold, colorReset)
		return fmt.Errorf("API key validation failed: %w", ve)
	default:
		if !promptSaveDespiteValidation(reader, ve) {
			return fmt.Errorf("setup cancelled by user after validation warning")
		}
	}

	model, err := chooseHostedModel(reader, os.Stdout, p, preferred)
	if err != nil {
		return err
	}
	configPath, err := saveProviderConfig(backend, apiKey, model)
	if err != nil {
		return err
	}

	wizardPrintf("\n%s✓ %s API key saved!%s\n", colorGreen, keyType, colorReset)
	wizardPrintf("  %sModel:%s %s\n", colorYellow, colorReset, model)
	wizardPrintf("  %sConfig:%s %s\n", colorYellow, colorReset, configPath)
	switch backend {
	case "glm":
		wizardPrintf("  %sEndpoint:%s Z.ai Coding Plan\n", colorYellow, colorReset)
	case "kimi":
		wizardPrintf("  %sEndpoint:%s Kimi Code (%s)\n", colorYellow, colorReset, config.KimiBaseURL)
	case "deepseek":
		wizardPrintf("  %sEndpoint:%s DeepSeek (api.deepseek.com/anthropic)\n", colorYellow, colorReset)
	}

	// Show next steps
	showNextSteps()

	return nil
}

func kimiPlanHint(out io.Writer) {
	fmt.Fprintln(out, "  K3.1 Pro is available on Plus. Pro unlocks 1M and Highspeed.")
	fmt.Fprintln(out, "  For a 256K limit run gokin models use k3.1-pro --context-window 262144")
}

// chooseHostedModel uses the same IDs and plan hints as "gokin models".
// Renewing a key should keep an existing selection, even a legacy model.
func chooseHostedModel(reader *bufio.Reader, out io.Writer, p *config.ProviderDef, preferred string) (string, error) {
	if preferred != "" {
		return preferred, nil
	}
	path, err := getConfigPath()
	if err != nil {
		return "", err
	}
	raw, err := loadRawConfigOrEmpty(path)
	if err != nil {
		return "", err
	}
	settings := ensureMap(raw, "model")
	saved, _ := settings["name"].(string)
	previous, _ := settings["provider"].(string)
	if previous != "" && previous != "auto" && previous != p.Name {
		saved = ""
	}
	choice := p.DefaultModel
	var options []string
	fmt.Fprintf(out, "\nChoose a %s model:\n", p.DisplayName)
	for _, m := range client.GetModelsForProvider(p.Name) {
		if m.ID == saved {
			choice = m.ID
		} else if m.Legacy {
			continue
		}
		options = append(options, m.ID)
		fmt.Fprintf(out, "  [%d] %s\n      %s\n", len(options), m.ID, m.Description)
	}
	if p.Name == "kimi" {
		kimiPlanHint(out)
	}
	for {
		fmt.Fprintf(out, "Enter a number or model ID [%s]: ", choice)
		line, err := reader.ReadString('\n')
		if err != nil {
			return "", fmt.Errorf("reading model selection: %w", err)
		}
		input := strings.ToLower(strings.TrimSpace(line))
		if input == "" {
			return choice, nil
		}
		if n, err := strconv.Atoi(input); err == nil && n > 0 && n <= len(options) {
			return options[n-1], nil
		}
		if slices.Contains(options, input) {
			return input, nil
		}
		fmt.Fprintln(out, "Choose one of the listed models.")
	}
}

// A gateway belongs to its old provider. Never forward a newly entered
// key to that gateway or let a saved preset undo an explicit selection.
func prepareProviderSelection(api, model map[string]any, provider string) {
	config.DiscardRemovedProviderSettings(api, model)
	value := func(section map[string]any, key string) string { s, _ := section[key].(string); return s }
	previous := config.Config{
		API:   config.APIConfig{ActiveProvider: value(api, "active_provider"), Backend: value(api, "backend")},
		Model: config.ModelConfig{Provider: value(model, "provider"), Name: value(model, "name"), Preset: value(model, "preset")},
	}
	// The sections can disagree. The loader gives an unlabelled api_key to the
	// api section's provider, even when the model section already names this one.
	if owner := previous.LegacyKeyOwner(); owner != provider && value(api, "api_key") != "" && value(api, "legacy_key_provider") == "" {
		api["legacy_key_provider"] = owner
	}
	if previous.ModelProvider() != provider {
		delete(model, "custom_base_url")
	}
	delete(model, "preset")
}

// saveProviderConfig persists backend + apiKey + default model without
// clobbering any unrelated fields already present in config.yaml (other
// provider keys, MCP servers, tools.allowed_dirs, theme, …).
//
// We load existing YAML as a generic tree, mutate only the api/model
// sections, and write atomically. If no config file exists yet, we start
// from an empty tree.
//
// The key is written to the provider-specific field (glm_key, deepseek_key, …).
// The legacy api.api_key field is preserved unless the saved configuration
// belongs to a removed provider.
func saveProviderConfig(backend, apiKey, modelName string) (string, error) {
	p := config.GetProvider(backend)
	if p == nil {
		return "", fmt.Errorf("unknown provider: %s", backend)
	}
	if modelName == "" {
		modelName = p.DefaultModel
	}

	configPath, err := getConfigPath()
	if err != nil {
		return "", fmt.Errorf("failed to get config path: %w", err)
	}

	if err := updateRawConfig(configPath, func(root map[string]any) {
		api := ensureMap(root, "api")
		model := ensureMap(root, "model")
		prepareProviderSelection(api, model, backend)
		// Write to the provider-specific key field (glm_key / deepseek_key).
		keyField := backend + "_key"
		api[keyField] = apiKey
		api["active_provider"] = backend
		api["backend"] = backend // keep legacy alias in sync for older readers

		model["provider"] = backend
		model["name"] = modelName
	}); err != nil {
		return "", fmt.Errorf("failed to save config: %w", err)
	}
	return configPath, nil
}

// saveOllamaConfig persists an Ollama setup (local or cloud) while preserving
// every other field already in config.yaml. Earlier wizard code used raw
// os.WriteFile with a hand-built YAML literal, which silently wiped every
// non-Ollama key (GLM/DeepSeek keys, MCP servers, aliases, …)
// the user had configured before running `gokin --setup` and picking Ollama.
//
// apiKey is optional — only the Cloud variant collects one, Local mode leaves
// it empty. serverURL is optional — Local users can keep the default
// localhost endpoint by submitting an empty value, Cloud users get the
// fixed ollama.com URL.
func saveOllamaConfig(apiKey, modelName, serverURL string) (string, error) {
	if modelName == "" {
		modelName = config.GetProvider("ollama").DefaultModel
	}

	configPath, err := getConfigPath()
	if err != nil {
		return "", fmt.Errorf("failed to get config path: %w", err)
	}

	if err := updateRawConfig(configPath, func(root map[string]any) {
		api := ensureMap(root, "api")
		model := ensureMap(root, "model")
		prepareProviderSelection(api, model, "ollama")
		api["active_provider"] = "ollama"
		api["backend"] = "ollama"
		// Reset ollama-specific fields before applying the current mode. Without
		// this, a user who ran Cloud setup (writing ollama_key + ollama_base_url=
		// https://ollama.com) and later re-ran the wizard picking Local with the
		// default endpoint would end up with stale cloud settings still in place.
		// An old override also takes priority over the newly chosen server.
		delete(model, "custom_base_url")
		delete(api, "ollama_key")
		delete(api, "ollama_base_url")
		if apiKey != "" {
			api["ollama_key"] = apiKey
		}
		if serverURL != "" {
			api["ollama_base_url"] = serverURL
		}

		model["provider"] = "ollama"
		model["name"] = modelName
	}); err != nil {
		return "", fmt.Errorf("failed to save config: %w", err)
	}
	return configPath, nil
}

// loadRawConfigOrEmpty reads config.yaml as a generic YAML tree so we can
// preserve unknown fields across a save. Missing file returns an empty map.
func loadRawConfigOrEmpty(path string) (map[string]any, error) {
	data, err := config.ReadConfigFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return map[string]any{}, nil
		}
		return nil, err
	}
	return parseRawConfig(path, data)
}

func parseRawConfig(path string, data []byte) (map[string]any, error) {
	if len(data) == 0 {
		return map[string]any{}, nil
	}
	var root map[string]any
	if err := yaml.Unmarshal(data, &root); err != nil {
		return nil, fmt.Errorf("failed to parse %s: %w", path, err)
	}
	if root == nil {
		root = map[string]any{}
	}
	return root, nil
}

// updateRawConfig holds the shared config writer lock across the entire
// read-modify-write cycle, so concurrent wizard updates cannot silently drop
// each other's fields and a full Config.Save cannot interleave publication.
func updateRawConfig(path string, mutate func(map[string]any)) error {
	return config.UpdateConfigFile(path, func(existing []byte) ([]byte, error) {
		root, err := parseRawConfig(path, existing)
		if err != nil {
			return nil, err
		}
		mutate(root)
		data, err := yaml.Marshal(root)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal config: %w", err)
		}
		return data, nil
	})
}

// ensureMap returns the submap at parent[key], creating it (and coercing
// legacy map[any]any shapes) if necessary.
func ensureMap(parent map[string]any, key string) map[string]any {
	switch sub := parent[key].(type) {
	case map[string]any:
		return sub
	case map[any]any:
		converted := make(map[string]any, len(sub))
		for k, v := range sub {
			converted[fmt.Sprintf("%v", k)] = v
		}
		parent[key] = converted
		return converted
	}
	fresh := map[string]any{}
	parent[key] = fresh
	return fresh
}

// writeFileAtomic writes data to path via a temp file + rename so an
// interrupted save can't leave a partial config on disk.
func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	if perm.Perm() != 0o600 {
		return fmt.Errorf("config files must use 0600 permissions")
	}
	return config.WriteConfigFile(path, data)
}

func setupOllama(reader *bufio.Reader, preferred string) error {
	wizardPrintf("\n  %sOllama%s\n\n", colorBold, colorReset)
	wizardPrintf("  %s1%s   Local or custom server\n", colorCyan, colorReset)
	wizardPrintf("  %s2%s   Ollama Cloud · API key required\n\n", colorCyan, colorReset)
	wizardPrintf("  %sMode%s [1]: ", colorCyan, colorReset)
	choice, err := reader.ReadString('\n')
	if err != nil {
		return fmt.Errorf("failed to read input: %w", err)
	}

	choice = strings.ToLower(strings.TrimSpace(choice))

	switch choice {
	case "", "1", "local":
		return setupOllamaLocal(reader, preferred)
	case "2", "cloud":
		return setupOllamaCloud(reader, preferred)
	default:
		wizardPrintf("\n%s⚠ Invalid choice, defaulting to Local.%s\n", colorYellow, colorReset)
		return setupOllamaLocal(reader, preferred)
	}
}

// An explicit --model is authoritative, including tags that look like
// hosted IDs. In interactive setup offer installed models before a fallback.
func chooseOllamaModel(reader *bufio.Reader, preferred string, installed []string) (string, error) {
	if preferred != "" {
		if err := config.ValidateModelSelection("ollama", "", preferred); err != nil {
			return "", err
		}
		return preferred, nil
	}
	choice := config.GetProvider("ollama").DefaultModel
	if len(installed) > 0 {
		choice = installed[0]
		wizardPrintf("\n  %sInstalled locally%s\n", colorBold, colorReset)
		for i, tag := range installed[:min(9, len(installed))] {
			wizardPrintf("  %s%d%s   %s\n", colorCyan, i+1, colorReset, tag)
		}
		if len(installed) > 9 {
			wizardPrintf("  %d more · use an exact tag from ollama list\n", len(installed)-9)
		}
		wizardPrintf("\n  Model number or tag [%s]: ", choice)
	} else {
		wizardPrintf("  Model tag [%s]: ", choice)
	}
	input, err := reader.ReadString('\n')
	if err != nil {
		return "", fmt.Errorf("reading Ollama model: %w", err)
	}
	tag := strings.TrimSpace(input)
	if tag == "" {
		tag = choice
	} else if n, err := strconv.Atoi(tag); err == nil && n > 0 && n <= min(9, len(installed)) {
		tag = installed[n-1]
	}
	if err := config.ValidateModelSelection("ollama", "", tag); err != nil {
		return "", err
	}
	return tag, nil
}

func setupOllamaLocal(reader *bufio.Reader, preferred string) error {
	var installed []string
	if preferred == "" {
		var err error
		installed, err = detectInstalledOllamaModels("")
		if err != nil {
			wizardPrintf("\n  Local Ollama unavailable. Run ollama serve or specify a server below.\n")
		} else if len(installed) == 0 {
			wizardPrintf("\n  No local models yet. Use ollama pull <tag> to install one.\n")
		}
	}
	modelName, err := chooseOllamaModel(reader, preferred, installed)
	if err != nil {
		return err
	}
	wizardPrintf("  Server URL [%s]: ", config.DefaultOllamaBaseURL)
	serverURL, err := reader.ReadString('\n')
	if err != nil {
		return fmt.Errorf("failed to read input: %w", err)
	}

	serverURL = strings.TrimSpace(serverURL)
	var serverHost string
	if serverURL != "" {
		endpoint, parseErr := url.Parse(serverURL)
		if parseErr != nil || endpoint.Hostname() == "" || endpoint.User != nil ||
			(endpoint.Scheme != "http" && endpoint.Scheme != "https") {
			return fmt.Errorf("enter an HTTP or HTTPS Ollama server URL without embedded credentials")
		}
		serverHost = endpoint.Host
	}

	configPath, err := saveOllamaConfig("", modelName, serverURL)
	if err != nil {
		return err
	}

	wizardPrintf("\n%s✓ Ollama Local configured!%s\n", colorGreen, colorReset)
	wizardPrintf("  %sConfig:%s %s\n", colorYellow, colorReset, configPath)
	wizardPrintf("  %sModel:%s %s\n", colorYellow, colorReset, modelName)
	if serverHost != "" {
		wizardPrintf("  %sServer:%s %s\n", colorYellow, colorReset, serverHost)
	}

	showOllamaLocalNextSteps(modelName)

	return nil
}

func setupOllamaCloud(reader *bufio.Reader, preferred string) error {
	wizardPrintf("\n  %sOllama Cloud%s   https://ollama.com/settings/keys\n", colorBold, colorReset)
	wizardPrintf("  Enter API key: ")
	apiKey, err := readSecretLine(reader)
	if err != nil {
		return err
	}

	if len(apiKey) < 10 {
		return fmt.Errorf("invalid API key format (too short)")
	}

	modelName, err := chooseOllamaModel(reader, preferred, nil)
	if err != nil {
		return err
	}
	configPath, err := saveOllamaConfig(apiKey, modelName, "https://ollama.com")
	if err != nil {
		return err
	}

	wizardPrintf("\n%s✓ Ollama Cloud configured!%s\n", colorGreen, colorReset)
	wizardPrintf("  %sConfig:%s %s\n", colorYellow, colorReset, configPath)
	wizardPrintf("  %sModel:%s %s\n", colorYellow, colorReset, modelName)
	wizardPrintf("  %sEndpoint:%s https://ollama.com\n", colorYellow, colorReset)

	showOllamaCloudNextSteps()

	return nil
}

func showNextSteps() {
	wizardPrintf("\n  %sNext Steps%s\n", colorBold, colorReset)
	wizardPrintf("  Open gokin in your project. Use /model to change models.\n")
	wizardPrintf("  /quickstart  Examples     /doctor  Check setup     /help  Commands\n\n")
}

func showOllamaLocalNextSteps(modelName string) {
	wizardPrintf("  Start Ollama with ollama serve and check for %s with ollama list.\n", modelName)
	showNextSteps()
}

func showOllamaCloudNextSteps() {
	wizardPrintf("  Ollama Cloud runs requests on the configured remote service.\n")
	showNextSteps()
}

// spin waits for validation. Keep control sequences out of piped output.
func spin(message string, done <-chan bool) {
	if !term.IsTerminal(int(os.Stdout.Fd())) || os.Getenv("TERM") == "dumb" {
		fmt.Println(message)
		<-done
		return
	}
	ticker := time.NewTicker(80 * time.Millisecond)
	defer ticker.Stop()
	start := time.Now()
	i := 0
	lastLineLen := 0
	clear := func() {
		if lastLineLen > 0 {
			wizardPrintf("\r%s\r", strings.Repeat(" ", lastLineLen))
		}
	}
	for {
		select {
		case <-done:
			clear()
			return
		case <-ticker.C:
			elapsed := time.Since(start)
			frame := spinnerFrames[i%len(spinnerFrames)]
			var line string
			if elapsed >= 3*time.Second {
				line = fmt.Sprintf("%s %s (%ds elapsed — Ctrl+C to abort)", frame, message, int(elapsed.Seconds()))
			} else {
				line = fmt.Sprintf("%s %s", frame, message)
			}
			if len(line) < lastLineLen {
				wizardPrintf("\r%s\r", strings.Repeat(" ", lastLineLen))
			}
			wizardPrintf("\r%s", line)
			lastLineLen = len(line)
			i++
		}
	}
}

// getConfigPath returns the path to the config file.
//
// Delegates to config.GetConfigPath() — previously this function had its own
// copy of the path-resolution logic with OPPOSITE macOS precedence (wizard
// preferred ~/.config while loader preferred ~/Library/Application Support).
// If a user ended up with BOTH files (e.g. manually migrated or re-installed),
// the wizard would save to one location while the loader read from the other
// — the user's newly-saved key would appear to be lost on next launch.
// Going through the loader's canonical helper eliminates that divergence by
// construction.
//
// The error return is preserved so callers don't need updating; we convert
// an empty path (loader's "couldn't resolve home dir" signal) into an error.
func getConfigPath() (string, error) {
	path := config.GetConfigPath()
	if path == "" {
		return "", fmt.Errorf("failed to resolve config path (HOME not set?)")
	}
	return path, nil
}

// detectInstalledOllamaModels returns a list of installed Ollama models.
func detectInstalledOllamaModels(serverURL string) ([]string, error) {
	if serverURL == "" {
		serverURL = config.DefaultOllamaBaseURL
	}

	baseURL, err := url.Parse(serverURL)
	if err != nil {
		return nil, fmt.Errorf("invalid server URL: %w", err)
	}

	client := api.NewClient(baseURL, &http.Client{Timeout: 5 * time.Second})

	resp, err := client.List(context.Background())
	if err != nil {
		return nil, err
	}

	models := make([]string, 0, len(resp.Models))
	for _, m := range resp.Models {
		if config.ValidateModelSelection("ollama", "", m.Name) == nil {
			models = append(models, m.Name)
		}
	}
	slices.Sort(models)
	return slices.Compact(models), nil
}

// ValidationKind classifies a key-validation result so the wizard can decide
// whether to hard-fail (bad key) or soft-fail (server was unreachable or
// returned an unexpected status — the key might still be fine).
type ValidationKind int

const (
	// ValidationUnknown covers classification gaps — treated as transient.
	ValidationUnknown ValidationKind = iota
	// ValidationBadKey means the provider explicitly rejected the key (401/403).
	ValidationBadKey
	// ValidationTransient covers network timeouts, 5xx, rate limits, unexpected
	// status codes — i.e. the provider didn't tell us the key is bad.
	ValidationTransient
)

// ValidationError is the structured error returned by validateAPIKey.
type ValidationError struct {
	Kind       ValidationKind
	StatusCode int
	Err        error
}

func (e *ValidationError) Error() string {
	if e == nil || e.Err == nil {
		return ""
	}
	return e.Err.Error()
}

func (e *ValidationError) Unwrap() error { return e.Err }

// validationTimeout bounds the online key check. Kept short so a slow or broken
// endpoint can't stall setup — failures above this threshold are classified as
// transient, not as "bad key".
const validationTimeout = 5 * time.Second

// validateAPIKey tests an API key by making a lightweight API call and returns
// a classified error. Nil means "server said 200-ish".
func validateAPIKey(backend, apiKey string) *ValidationError {
	ctx, cancel := context.WithTimeout(context.Background(), validationTimeout)
	defer cancel()

	p := config.GetProvider(backend)
	if p == nil {
		return &ValidationError{Kind: ValidationTransient, Err: fmt.Errorf("unknown provider %q", backend)}
	}

	if p.KeyValidation.URL == "" {
		if len(apiKey) < 20 {
			return &ValidationError{Kind: ValidationBadKey, Err: fmt.Errorf("API key seems too short for %s", backend)}
		}
		return nil
	}

	return validateWithProviderConfig(ctx, p, apiKey)
}

// validateAPIKeyReal is retained for backward compatibility with existing tests.
// Deprecated: use validateAPIKey and inspect ValidationError.Kind instead.
func validateAPIKeyReal(backend, apiKey string) error {
	if ve := validateAPIKey(backend, apiKey); ve != nil {
		return ve
	}
	return nil
}

func validateWithProviderConfig(ctx context.Context, p *config.ProviderDef, apiKey string) *ValidationError {
	v := p.KeyValidation
	reqURL := v.URL

	if v.AuthMode == "query" && v.QueryParam != "" {
		// url.QueryEscape, not raw concatenation: a connection failure below
		// wraps the underlying *url.Error (which embeds the full request
		// URL) into a message that gets printed to the terminal — an
		// unescaped key would leak in cleartext there, and any key
		// containing "&"/"#"/"%" would already mangle the request itself.
		// Currently unreachable in production (all 5 shipped providers use
		// AuthMode "bearer"), but a real latent defect for the next
		// query-auth provider registered.
		reqURL += "?" + v.QueryParam + "=" + url.QueryEscape(apiKey)
	}

	req, err := http.NewRequestWithContext(ctx, "GET", reqURL, nil)
	if err != nil {
		return &ValidationError{Kind: ValidationTransient, Err: err}
	}

	switch v.AuthMode {
	case "bearer":
		req.Header.Set("Authorization", "Bearer "+apiKey)
	case "header":
		if v.HeaderName == "" {
			return &ValidationError{Kind: ValidationTransient, Err: fmt.Errorf("provider %s key validation misconfigured: missing header name", p.Name)}
		}
		req.Header.Set(v.HeaderName, apiKey)
	}

	for k, val := range v.ExtraHeaders {
		req.Header.Set(k, val)
	}

	httpClient, err := security.CreateDefaultHTTPClient()
	if err != nil {
		return &ValidationError{Kind: ValidationTransient, Err: fmt.Errorf("failed to create HTTP client: %w", err)}
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		// Context-deadline / DNS / TLS / connect failures. Not a bad-key signal.
		return &ValidationError{Kind: ValidationTransient, Err: fmt.Errorf("connection error: %w", err)}
	}
	_ = resp.Body.Close()

	if resp.StatusCode == 401 || resp.StatusCode == 403 {
		return &ValidationError{Kind: ValidationBadKey, StatusCode: resp.StatusCode, Err: fmt.Errorf("invalid API key (HTTP %d)", resp.StatusCode)}
	}

	okStatuses := v.SuccessStatuses
	if len(okStatuses) == 0 {
		okStatuses = []int{200}
	}
	if slices.Contains(okStatuses, resp.StatusCode) {
		return nil
	}

	// Any other status (404/429/5xx/…) — server is reachable but returned
	// something we don't know how to interpret. The key may still be fine,
	// so let the caller soft-fail instead of dead-ending setup.
	return &ValidationError{Kind: ValidationTransient, StatusCode: resp.StatusCode, Err: fmt.Errorf("unexpected response (HTTP %d)", resp.StatusCode)}
}

// shouldSkipValidation returns true when the user opted out via env.
// Useful in CI, during network-restricted demos, or when a provider endpoint
// is known to be flaky.
func shouldSkipValidation() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv("GOKIN_SKIP_VALIDATION")))
	return v == "1" || v == "true" || v == "yes"
}

// runValidation runs validateAPIKey behind the spinner, respecting the skip
// env var. Returns nil on success or user-opted-skip.
func runValidation(backend, apiKey string) *ValidationError {
	if shouldSkipValidation() {
		wizardPrintf("%s⏭ Skipping validation (GOKIN_SKIP_VALIDATION set).%s\n", colorYellow, colorReset)
		return nil
	}
	done := make(chan bool, 1)
	var ve *ValidationError
	go func() {
		defer func() {
			if r := recover(); r != nil {
				ve = &ValidationError{Kind: ValidationTransient, Err: fmt.Errorf("validation panic: %v", r)}
			}
			done <- true
		}()
		ve = validateAPIKey(backend, apiKey)
	}()
	spin("Validating API key...", done)
	return ve
}

// promptSaveDespiteValidation asks the user whether to save a key that failed
// transient validation. Returns true to proceed, false to abort.
func promptSaveDespiteValidation(reader *bufio.Reader, ve *ValidationError) bool {
	wizardPrintf("\n%s⚠ Could not verify the key online: %s%s\n", colorYellow, ve.Error(), colorReset)
	wizardPrintf("  This is usually a network/endpoint hiccup — the key itself may be fine.\n")
	wizardPrintf("%sSave it anyway and continue? [Y/n]:%s ", colorCyan, colorReset)

	answer, err := reader.ReadString('\n')
	if err != nil {
		return false
	}
	answer = strings.TrimSpace(strings.ToLower(answer))
	return answer == "" || answer == "y" || answer == "yes"
}
