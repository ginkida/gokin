package setup

import (
	"bufio"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gokin/internal/config"
)

// TestBuildSetupChoices verifies that setup choices are built correctly.
// OAuth flows were removed in v0.65.0; only API-key / Ollama choices remain.
func TestBuildSetupChoices(t *testing.T) {
	choices := buildSetupChoices()

	if len(choices) == 0 {
		t.Error("expected at least one setup choice")
	}
}

// TestBuildSetupChoices_APIProviders verifies API provider choices
func TestBuildSetupChoices_APIProviders(t *testing.T) {
	choices := buildSetupChoices()

	// Check that we have API provider choices
	for _, choice := range choices {
		if strings.HasPrefix(choice.Action, "api:") {
			provider := strings.TrimPrefix(choice.Action, "api:")
			if choice.Title == "" {
				t.Errorf("API choice for %s has empty title", provider)
			}
			if len(choice.Lines) == 0 {
				t.Errorf("API choice for %s has no description lines", provider)
			}
		}
	}
}

// TestBuildSetupChoices_GLMFirst verifies GLM is shown first in the wizard.
// v0.100.31 made GLM (Z.AI) the default/primary provider; the wizard's ordering
// must reflect that — not the registry order (which is preserved for other callers).
func TestBuildSetupChoices_GLMFirst(t *testing.T) {
	choices := buildSetupChoices()
	if len(choices) == 0 {
		t.Fatal("no choices")
	}
	first := choices[0]
	if first.Action != "api:glm" {
		t.Errorf("first choice action = %q, want %q", first.Action, "api:glm")
	}
	if !strings.Contains(strings.ToLower(first.Title), "glm") {
		t.Errorf("first choice title = %q, want to contain 'GLM'", first.Title)
	}
	if !strings.Contains(strings.ToLower(first.Title), "recommended") {
		t.Errorf("GLM (the default) should be labeled recommended, got %q", first.Title)
	}
}

// TestBuildSetupChoices_OllamaLast verifies Ollama is the last option — local
// install is a niche path; cloud providers should come first.
func TestBuildSetupChoices_OllamaLast(t *testing.T) {
	choices := buildSetupChoices()
	if len(choices) == 0 {
		t.Fatal("no choices")
	}
	last := choices[len(choices)-1]
	if last.Action != "ollama" {
		t.Errorf("last choice action = %q, want %q", last.Action, "ollama")
	}
}

// TestBuildSetupChoices_Ollama verifies Ollama local choice
func TestBuildSetupChoices_Ollama(t *testing.T) {
	choices := buildSetupChoices()

	foundOllama := false
	for _, choice := range choices {
		if choice.Action == "ollama" {
			foundOllama = true
			if choice.Title == "" {
				t.Error("Ollama choice has empty title")
			}
			if len(choice.Lines) == 0 {
				t.Error("Ollama choice has no description lines")
			}
		}
	}

	if !foundOllama {
		t.Error("expected to find ollama choice")
	}
}

// TestDetectEnvAPIKeys_LegacyGOKIN_APIKEY_Ignored verifies that the legacy
// GOKIN_API_KEY env var is no longer picked up as a gemini key — gemini was
// removed as a provider in v0.65 and the old code path dead-ended the wizard
// with "unknown provider: gemini" at validation time. Now the wizard simply
// ignores GOKIN_API_KEY (we don't know which provider it belongs to) and
// falls through to the interactive picker.
func TestDetectEnvAPIKeys_LegacyGOKIN_APIKEY_Ignored(t *testing.T) {
	clearSetupKeys(t)
	t.Setenv("GOKIN_API_KEY", "test-key-123")

	envVar, backend, key := detectEnvAPIKeys("")

	if envVar != "" || backend != "" || key != "" {
		t.Errorf("GOKIN_API_KEY alone must not be auto-claimed by any provider — got envVar=%q backend=%q key=%q", envVar, backend, key)
	}
}

// TestDetectEnvAPIKeys_ProviderSpecific verifies provider-specific env vars
func TestDetectEnvAPIKeys_ProviderSpecific(t *testing.T) {
	clearSetupKeys(t)
	// Set only GLM
	t.Setenv("GOKIN_GLM_KEY", "glm-test-key")

	envVar, backend, key := detectEnvAPIKeys("")

	if envVar != "GOKIN_GLM_KEY" {
		t.Errorf("envVar = %q, want %q", envVar, "GOKIN_GLM_KEY")
	}
	if backend != "glm" {
		t.Errorf("backend = %q, want %q", backend, "glm")
	}
	if key != "glm-test-key" {
		t.Errorf("key = %q, want %q", key, "glm-test-key")
	}
}

// TestDetectEnvAPIKeys_NoneFound verifies empty result when no keys present
func TestDetectEnvAPIKeys_NoneFound(t *testing.T) {
	clearSetupKeys(t)
	envVar, backend, key := detectEnvAPIKeys("")

	if envVar != "" {
		t.Errorf("envVar = %q, want empty", envVar)
	}
	if backend != "" {
		t.Errorf("backend = %q, want empty", backend)
	}
	if key != "" {
		t.Errorf("key = %q, want empty", key)
	}
}

// TestSetupChoice_Structure verifies setupChoice struct
func TestSetupChoice_Structure(t *testing.T) {
	choice := setupChoice{
		Action: "test-action",
		Title:  "Test Title",
		Lines:  []string{"Line 1", "Line 2", "Line 3"},
	}

	if choice.Action != "test-action" {
		t.Errorf("Action = %q, want %q", choice.Action, "test-action")
	}
	if choice.Title != "Test Title" {
		t.Errorf("Title = %q, want %q", choice.Title, "Test Title")
	}
	if len(choice.Lines) != 3 {
		t.Errorf("len(Lines) = %d, want 3", len(choice.Lines))
	}
}

// TestColorCodes verifies ANSI color codes are defined
func TestColorCodes(t *testing.T) {
	// Verify color codes are not empty
	if colorReset == "" {
		t.Error("colorReset is empty")
	}
	if colorRed == "" {
		t.Error("colorRed is empty")
	}
	if colorGreen == "" {
		t.Error("colorGreen is empty")
	}
	if colorYellow == "" {
		t.Error("colorYellow is empty")
	}
	if colorCyan == "" {
		t.Error("colorCyan is empty")
	}
	if colorBold == "" {
		t.Error("colorBold is empty")
	}
}

// TestWelcomeMessage verifies welcome message is defined
func TestWelcomeMessage(t *testing.T) {
	if welcomeMessage == "" {
		t.Error("welcomeMessage is empty")
	}

	// Verify it contains expected content
	if !strings.Contains(welcomeMessage, "Gokin") {
		t.Error("welcomeMessage should contain 'Gokin'")
	}
}

// TestSpinnerFrames verifies spinner animation frames
func TestSpinnerFrames(t *testing.T) {
	if len(spinnerFrames) == 0 {
		t.Error("spinnerFrames is empty")
	}

	// Should have enough frames for animation
	if len(spinnerFrames) < 5 {
		t.Errorf("spinnerFrames has only %d frames, want at least 5", len(spinnerFrames))
	}
}

// TestGetConfigPath verifies config path detection
func TestGetConfigPath(t *testing.T) {
	configPath, err := getConfigPath()
	if err != nil {
		t.Fatalf("getConfigPath() error = %v", err)
	}

	// Should return a valid path
	if configPath == "" {
		t.Error("configPath is empty")
	}

	// Should be an absolute path
	if !filepath.IsAbs(configPath) {
		t.Errorf("configPath = %q, want absolute path", configPath)
	}

	// Should contain expected directory and filename
	if !strings.Contains(configPath, ".config") && !strings.Contains(configPath, "AppData") {
		t.Logf("configPath = %q (may vary by OS)", configPath)
	}
}

// TestGetConfigPath_WithHome verifies config path respects XDG_CONFIG_HOME
func TestGetConfigPath_WithHome(t *testing.T) {
	// Save original
	original := os.Getenv("XDG_CONFIG_HOME")
	defer func() {
		if original != "" {
			os.Setenv("XDG_CONFIG_HOME", original)
		} else {
			os.Unsetenv("XDG_CONFIG_HOME")
		}
	}()

	// Set custom config home
	tmpDir := t.TempDir()
	os.Setenv("XDG_CONFIG_HOME", tmpDir)

	configPath, err := getConfigPath()
	if err != nil {
		t.Fatalf("getConfigPath() error = %v", err)
	}

	// Should use XDG_CONFIG_HOME
	if !strings.HasPrefix(configPath, tmpDir) {
		t.Errorf("configPath = %q, want to start with %q", configPath, tmpDir)
	}
}

// TestValidateAPIKeyReal_WithEmptyKey verifies validation with empty key
func TestValidateAPIKeyReal_WithEmptyKey(t *testing.T) {
	err := validateAPIKeyReal("gemini", "")
	if err == nil {
		t.Error("expected error for empty API key")
	}
}

// TestValidateAPIKeyReal_WithInvalidBackend verifies validation with invalid backend
func TestValidateAPIKeyReal_WithInvalidBackend(t *testing.T) {
	err := validateAPIKeyReal("invalid-backend", "some-key")
	if err == nil {
		t.Error("expected error for invalid backend")
	}
}

// TestProvidersExist verifies config.Providers is accessible
func TestProvidersExist(t *testing.T) {
	if len(config.Providers) == 0 {
		t.Error("config.Providers is empty")
	}
}

// TestGetProvider verifies provider lookup
func TestGetProvider(t *testing.T) {
	// Test with known provider
	provider := config.GetProvider("glm")
	if provider == nil {
		t.Fatal("expected to find glm provider")
	}
	if provider.Name != "glm" {
		t.Errorf("provider.Name = %q, want %q", provider.Name, "glm")
	}

	// Test with nil for non-existent provider
	provider = config.GetProvider("nonexistent-provider-xyz")
	if provider != nil {
		t.Error("expected nil for non-existent provider")
	}
}

// TestProviderEnvVars verifies providers have env vars configured
func TestProviderEnvVars(t *testing.T) {
	for _, provider := range config.Providers {
		if len(provider.EnvVars) == 0 {
			t.Logf("Provider %s has no env vars (may be OAuth-only)", provider.Name)
		}
	}
}

// TestProviderSetupURLs verifies providers have setup URLs
func TestProviderSetupURLs(t *testing.T) {
	for _, provider := range config.Providers {
		if provider.SetupKeyURL == "" {
			t.Logf("Provider %s has no setup URL", provider.Name)
		}
	}
}

// TestSetupActionTypes verifies all action types are valid
func TestSetupActionTypes(t *testing.T) {
	choices := buildSetupChoices()

	validPrefixes := []string{
		"oauth-",
		"api:",
		"ollama",
	}

	for _, choice := range choices {
		valid := false
		for _, prefix := range validPrefixes {
			if strings.HasPrefix(choice.Action, prefix) {
				valid = true
				break
			}
		}
		if !valid {
			t.Errorf("Invalid action type: %q", choice.Action)
		}
	}
}

// TestSetupChoiceTitles verifies all choices have titles
func TestSetupChoiceTitles(t *testing.T) {
	choices := buildSetupChoices()

	for i, choice := range choices {
		if choice.Title == "" {
			t.Errorf("Choice[%d] has empty title (action: %q)", i, choice.Action)
		}
	}
}

// TestSetupChoiceDescriptions verifies all choices have description lines
func TestSetupChoiceDescriptions(t *testing.T) {
	choices := buildSetupChoices()

	for i, choice := range choices {
		if len(choice.Lines) == 0 {
			t.Errorf("Choice[%d] (%s) has no description lines", i, choice.Action)
		}
	}
}

// TestValidateAPIKeyReal tests real API validation calls.
// Skipped in short mode since it makes real HTTP requests.
func TestValidateAPIKeyReal(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real HTTP validation tests in short mode")
	}

	providers := []string{"glm", "deepseek", "anthropic", "glm", "deepseek"}
	for _, provider := range providers {
		t.Run(provider, func(t *testing.T) {
			err := validateAPIKeyReal(provider, "test-key")
			// Should return an error for invalid keys, but must not panic
			if err == nil {
				t.Logf("warning: %s validation succeeded with fake key", provider)
			}
		})
	}
}

func clearSetupKeys(t *testing.T) {
	t.Helper()
	t.Setenv("GOKIN_API_KEY", "")
	for _, p := range config.Providers {
		for _, env := range p.EnvVars {
			t.Setenv(env, "")
		}
	}
}

func TestHostedModelPicker(t *testing.T) {
	withTempConfigDir(t)
	for _, tc := range []struct{ provider, input, want string }{
		{"kimi", "bad\n0\n4\n2\n", "k3.1-pro"},
		{"kimi", "K3.1-Pro-Highspeed\n", "k3.1-pro-highspeed"},
		{"kimi", "\n", config.DefaultKimiModel},
		{"glm", "glm-5.4\n", "glm-5.4"},
		{"deepseek", "deepseek-v4-pro\n", "deepseek-v4-pro"},
	} {
		var prompt strings.Builder
		model, err := chooseHostedModel(bufio.NewReader(strings.NewReader(tc.input)), &prompt, config.GetProvider(tc.provider), "")
		if err != nil || model != tc.want || strings.Contains(prompt.String(), "Legacy") {
			t.Errorf("picked %q, %v for %q, want %q. Prompt: %s", model, err, tc.input, tc.want, prompt.String())
		}
		if tc.provider == "kimi" && (!strings.Contains(prompt.String(), "Plus up to 256K") || !strings.Contains(prompt.String(), "2x quota")) {
			t.Errorf("missing plan advice: %s", prompt.String())
		}
	}
}

func TestKimiSetupPreservesChoiceAndEnvironmentCredential(t *testing.T) {
	withTempConfigDir(t)
	withStdinTerminal(t, false)
	clearSetupKeys(t)
	t.Setenv("GOKIN_SKIP_VALIDATION", "1")
	t.Setenv("MOONSHOT_API_KEY", "developer-platform-key")
	if env, _, _ := detectEnvAPIKeys(""); env != "" {
		t.Fatal("developer platform key was used for Kimi Code")
	}
	if err := setupAPIKey(bufio.NewReader(strings.NewReader("saved-key-for-test\n2\n")), "kimi", ""); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOKIN_KIMI_KEY", "private-env-only-key")
	if err := runSetupWizard(bufio.NewReader(strings.NewReader("y\n\n")), "", ""); err != nil {
		t.Fatal(err)
	}
	raw := readConfigYAML(t)
	if raw["api"].(map[string]any)["kimi_key"] != "saved-key-for-test" || raw["model"].(map[string]any)["name"] != config.KimiProModel {
		t.Fatal("setup replaced a stored credential or reset the Kimi model")
	}
}

func TestSetupWizardForExactKimiModel(t *testing.T) {
	withTempConfigDir(t)
	withStdinTerminal(t, false)
	clearSetupKeys(t)
	t.Setenv("GOKIN_SKIP_VALIDATION", "1")
	t.Setenv("GOKIN_GLM_KEY", "other-provider-credential")
	t.Setenv("GOKIN_KIMI_KEY", "private-env-key")
	if err := runSetupWizard(bufio.NewReader(strings.NewReader("y\n")), "", "k3.1-pro"); err != nil {
		t.Fatal(err)
	}
	raw := readConfigYAML(t)
	api, model := raw["api"].(map[string]any), raw["model"].(map[string]any)
	if api["active_provider"] != "kimi" || model["name"] != "k3.1-pro" || api["kimi_key"] != nil || api["glm_key"] != nil {
		t.Fatal("setup saved unrelated credentials or the wrong provider")
	}
	if err := runSetupWizard(bufio.NewReader(strings.NewReader("")), "glm", "k3.1-pro"); err == nil || !strings.Contains(err.Error(), "gokin models") {
		t.Errorf("foreign model was not rejected before setup: %v", err)
	}
}

func TestWizardProviderMenuFitsAndAcceptsProviderNames(t *testing.T) {
	withTempConfigDir(t)
	withStdinTerminal(t, false)
	clearSetupKeys(t)
	t.Setenv("NO_COLOR", "1")
	t.Setenv("GOKIN_SKIP_VALIDATION", "1")
	const secret = "test-synthetic-credential"
	var err error
	output := captureStdout(t, func() {
		input := bufio.NewReader(strings.NewReader("KIMI\n" + secret + "\n2\n"))
		err = runSetupWizard(input, "", "")
	})
	if err != nil {
		t.Fatal(err)
	}
	menu, _, found := strings.Cut(output, "Provider (1-")
	if !found || strings.Count(menu, "\n") >= 24 || strings.ContainsAny(output, "\033\r") ||
		strings.Contains(output, secret) {
		t.Fatal("provider menu does not fit, leaked a credential or printed raw terminal controls")
	}
	for _, name := range []string{"GLM", "DeepSeek", "Kimi Code", "Ollama"} {
		if !strings.Contains(menu, name) {
			t.Errorf("missing %s in provider menu", name)
		}
	}
	model := readConfigYAML(t)["model"].(map[string]any)
	if model["name"] != config.KimiProModel || model["provider"] != "kimi" {
		t.Fatal("provider name and model number did not select Kimi Pro")
	}
}

func TestWizardExactOllamaModelIsPreservedAcrossServerChanges(t *testing.T) {
	withTempConfigDir(t)
	withStdinTerminal(t, false)
	clearSetupKeys(t)
	path, err := saveOllamaConfig("", "old", "http://127.0.0.1:8888")
	if err != nil {
		t.Fatal(err)
	}
	if err := updateRawConfig(path, func(raw map[string]any) {
		ensureMap(raw, "model")["custom_base_url"] = "http://127.0.0.1:9999"
	}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ input, tag, endpoint string }{
		{"local\nhttp://127.0.0.1:8765\n", "k3.1-pro", "http://127.0.0.1:8765"},
		{"cloud\nsynthetic-test-key\n", "local/qwen3:14b", "https://ollama.com"},
	} {
		if err := runSetupWizard(bufio.NewReader(strings.NewReader(tc.input)), "ollama", tc.tag); err != nil {
			t.Fatal(err)
		}
		raw := readConfigYAML(t)
		model, api := raw["model"].(map[string]any), raw["api"].(map[string]any)
		if model["name"] != tc.tag || model["provider"] != "ollama" ||
			model["custom_base_url"] != nil || api["ollama_base_url"] != tc.endpoint {
			t.Fatal("wizard ignored the explicit provider, tag or server")
		}
	}
}

func TestWizardOffersInstalledOllamaTags(t *testing.T) {
	installed := []string{"deepseek-r1:8b", "team/coder:latest"}
	for _, tc := range []struct{ input, want string }{
		{"\n", installed[0]}, {"2\n", installed[1]}, {"other:7b\n", "other:7b"},
	} {
		got, err := chooseOllamaModel(bufio.NewReader(strings.NewReader(tc.input)), "", installed)
		if err != nil || tc.want != got {
			t.Errorf("selected %q, %v, want %q", got, err, tc.want)
		}
	}
}

func TestSetupKeepsLegacyKeyWithItsProviderWhenSectionsDisagree(t *testing.T) {
	for _, tc := range []struct{ name, raw, owner string }{
		{"api section owns the key", "api: {active_provider: glm, api_key: owned}\nmodel: {provider: ollama, name: 'local:latest'}\n", "glm"},
		{"preset", "api: {active_provider: deepseek, api_key: owned}\nmodel: {preset: ollama}\n", "deepseek"},
		{"built-in backend is not a choice", "api: {backend: glm, api_key: owned}\nmodel: {provider: deepseek}\n", "deepseek"},
		{"existing label", "api: {active_provider: ollama, legacy_key_provider: glm, api_key: owned}\nmodel: {provider: ollama}\n", "glm"},
	} {
		for _, target := range []string{"ollama", "glm", "deepseek"} {
			t.Run(tc.name+"/"+target, func(t *testing.T) {
				dir := t.TempDir()
				t.Setenv("HOME", dir)
				t.Setenv("XDG_CONFIG_HOME", dir)
				t.Setenv("GOKIN_SKIP_KEY_VALIDATION", "true")
				for _, env := range []string{"GOKIN_API_KEY", "GOKIN_MODEL", "GOKIN_BACKEND"} {
					t.Setenv(env, "")
				}
				for _, p := range config.Providers {
					for _, env := range p.EnvVars {
						t.Setenv(env, "")
					}
				}
				t.Chdir(dir)
				path := config.GetConfigPath()
				if err := config.WriteConfigFile(path, []byte(tc.raw)); err != nil {
					t.Fatal(err)
				}
				if target == "ollama" {
					if _, err := saveOllamaConfig("", "local:latest", ""); err != nil {
						t.Fatal(err)
					}
				} else if _, err := saveProviderConfig(target, "new-key", ""); err != nil {
					t.Fatal(err)
				}
				cfg, err := config.Load()
				if err != nil {
					t.Fatal(err)
				}
				if err := config.NormalizeConfig(cfg); err != nil {
					t.Fatal(err)
				}
				if cfg.Model.Provider != target {
					t.Fatalf("provider = %q", cfg.Model.Provider)
				}
				for _, p := range []string{"glm", "deepseek"} {
					want := ""
					if p == tc.owner {
						want = "owned"
					}
					if got := cfg.API.LegacyKeyFor(p); got != want {
						t.Fatalf("%s received %q, want %q", p, got, want)
					}
				}
			})
		}
	}
}
