package config

import (
	"os"
	"path/filepath"
	"testing"
)

func startConfig(t *testing.T, path string) *Config {
	t.Helper()
	cfg, err := LoadFrom(path)
	if err != nil {
		t.Fatal(err)
	}
	MigrateConfig(cfg)
	if err := NormalizeConfig(cfg); err != nil {
		t.Fatal(err)
	}
	return cfg
}

func toggleBell(t *testing.T, cfg *Config) *Config {
	t.Helper()
	next := cfg.Clone() // the TUI saves a copy, then publishes it
	next.UI.Bell = !next.UI.Bell
	if err := next.Save(); err != nil {
		t.Fatal(err)
	}
	return next
}

func TestSettingsSaveKeepsModelSelectedByAnotherProcess(t *testing.T) {
	for name, raw := range map[string]string{
		"full":         "api: {active_provider: glm, backend: glm, glm_key: g, api_key: old}\nmodel: {provider: glm, name: glm-5.4}\n",
		"model only":   "api: {glm_key: g, api_key: old}\nmodel: {name: glm-5.4}\n",
		"preset":       "api: {glm_key: g, api_key: old}\nmodel: {preset: balanced}\n",
		"own endpoint": "api: {active_provider: glm, glm_key: g, api_key: old}\nmodel: {name: glm-5.4, custom_base_url: 'https://glm.invalid'}\n",
	} {
		t.Run(name, func(t *testing.T) {
			path := isolateConfigEnv(t)
			loadRawConfig(t, path, raw)
			tui := startConfig(t, path)
			running := tui.Model.Name

			window := 131072
			if _, err := SaveModelSelection(path, "kimi", KimiProModel, &window); err != nil {
				t.Fatal(err)
			}
			for range 2 { // the first save must not claim the selection either
				tui = toggleBell(t, tui)
				got := startConfig(t, path)
				if got.API.ActiveProvider != "kimi" || got.API.Backend != "kimi" || got.Model.Provider != "kimi" ||
					got.Model.Name != KimiProModel || got.Model.Preset != "" || got.Model.CustomBaseURL != "" ||
					got.Context.InputWindow("kimi", KimiProModel) != window {
					t.Fatalf("selection undone: %s/%s", got.Model.Provider, got.Model.Name)
				}
				if got.UI.Bell != tui.UI.Bell || got.API.GLMKey != "g" {
					t.Fatal("the TUI's own settings were not saved")
				}
				if got.API.LegacyKeyFor("glm") != "old" || got.API.LegacyKeyFor("kimi") != "" {
					t.Fatal("api_key moved to another provider")
				}
			}
			if tui.Model.Name != running {
				t.Fatal("saving switched the running session")
			}

			// A model chosen in this TUI afterwards is the newest choice.
			next := tui.Clone()
			next.SelectProvider(GetProvider("deepseek"))
			next.CommitPreferenceChanges(tui)
			if err := next.Save(); err != nil {
				t.Fatal(err)
			}
			if got := startConfig(t, path); got.Model.Provider != "deepseek" || got.API.LegacyKeyFor("glm") != "old" || got.API.LegacyKeyFor("deepseek") != "" {
				t.Fatalf("own selection lost: %s", got.Model.Provider)
			}
		})
	}
}

func TestSettingsSaveKeepsLoginFromAnotherProcess(t *testing.T) {
	path := isolateConfigEnv(t)
	loadRawConfig(t, path, "api: {active_provider: glm, glm_key: g}\nmodel: {provider: glm, name: glm-5.4}\n")
	tui, other := startConfig(t, path), startConfig(t, path)

	other.API.SetProviderKey("kimi", "k")
	other.SelectProvider(GetProvider("kimi"))
	if err := other.Save(); err != nil {
		t.Fatal(err)
	}
	tui = toggleBell(t, tui)
	if got := startConfig(t, path); got.API.ActiveProvider != "kimi" || got.API.GetActiveKey() != "k" {
		t.Fatal("the kept provider lost its key")
	}
	// Removing a key here still reaches the file.
	tui.API.ForgetProviderKey("glm")
	if err := tui.Save(); err != nil {
		t.Fatal(err)
	}
	if got := startConfig(t, path); got.API.GLMKey != "" || got.API.KimiKey != "k" {
		t.Fatal("logout was undone")
	}
}

func TestSettingsSaveWithRunOverrideKeepsNewerSelection(t *testing.T) {
	path := isolateConfigEnv(t)
	loadRawConfig(t, path, "api: {active_provider: glm, glm_key: g}\nmodel: {provider: glm, name: glm-5.4}\n")
	tui := startConfig(t, path)
	finish := tui.TrackRunOverrides()
	tui.SelectProvider(GetProvider("ollama"))
	finish()
	if _, err := SaveModelSelection(path, "deepseek", "deepseek-v4-pro", nil); err != nil {
		t.Fatal(err)
	}
	toggleBell(t, tui)
	if got := startConfig(t, path); got.Model.Provider != "deepseek" {
		t.Fatalf("provider = %q", got.Model.Provider)
	}
}

func TestSettingsSaveReplacesEmptiedConfig(t *testing.T) {
	path := isolateConfigEnv(t)
	loadRawConfig(t, path, "api: {active_provider: deepseek, deepseek_key: d}\n")
	tui := startConfig(t, path)
	for _, broken := range []string{"", "api: [", "text"} {
		if err := os.WriteFile(path, []byte(broken), 0600); err != nil {
			t.Fatal(err)
		}
		tui = toggleBell(t, tui)
		if got := startConfig(t, path); got.API.ActiveProvider != "deepseek" || got.API.DeepSeekKey != "d" {
			t.Fatalf("%q: settings lost", broken)
		}
	}
}

func TestProjectModelSettingsStayOutOfUserConfig(t *testing.T) {
	path := isolateConfigEnv(t)
	if err := os.MkdirAll(".gokin", 0755); err != nil {
		t.Fatal(err)
	}
	project := filepath.Join(".gokin", "config.yaml")
	if err := os.WriteFile(project, []byte(`model: {name: k3.1-pro, reasoning_effort: low}
context: {max_input_tokens: 40000, model_windows: {"kimi/k3.1-pro": 65536, "ollama/local:latest": 8192}}
`), 0600); err != nil {
		t.Fatal(err)
	}
	loadRawConfig(t, path, `api: {kimi_key: k}
model: {name: k3.2-flash, reasoning_effort: max}
context: {max_input_tokens: 90000, model_windows: {"kimi/k3.1-pro": 262144, "glm/glm-5.4": 500000}}
`)
	tui := startConfig(t, path)
	tui = toggleBell(t, tui)
	if tui.Model.Name != KimiProModel || tui.Context.InputWindow("kimi", KimiProModel) != 65536 || tui.Context.MaxInputTokens != 40000 {
		t.Fatal("the project settings are not in effect")
	}
	if err := os.Remove(project); err != nil {
		t.Fatal(err)
	}
	got := startConfig(t, path)
	if got.Context.InputWindow("kimi", KimiProModel) != 262144 || got.Context.ModelWindows["glm/glm-5.4"] != 500000 ||
		len(got.Context.ModelWindows) != 2 || got.Context.MaxInputTokens != 90000 {
		t.Fatalf("project context limits saved globally: %+v", got.Context)
	}
	if got.Model.Name != DefaultKimiModel || got.Model.ReasoningEffort != "max" {
		t.Fatalf("project model saved globally: %s/%s", got.Model.Name, got.Model.ReasoningEffort)
	}
}

func TestProjectCredentialsStayOutOfUserConfig(t *testing.T) {
	for name, load := range map[string]func(t *testing.T, path string) *Config{
		"current directory": startConfig,
		"project directory": func(t *testing.T, _ string) *Config {
			dir, err := os.Getwd()
			if err != nil {
				t.Fatal(err)
			}
			t.Chdir(t.TempDir())
			cfg, err := LoadWithProjectDir(dir)
			if err != nil || NormalizeConfig(cfg) != nil {
				t.Fatal(err)
			}
			return cfg
		},
	} {
		t.Run(name, func(t *testing.T) {
			path := isolateConfigEnv(t)
			SetExplicitConfigPath(path)
			t.Cleanup(func() { SetExplicitConfigPath("") })
			if err := os.MkdirAll(".gokin", 0755); err != nil {
				t.Fatal(err)
			}
			project := filepath.Join(".gokin", "config.yaml")
			write := func(raw string) {
				t.Helper()
				if err := os.WriteFile(project, []byte(raw), 0600); err != nil {
					t.Fatal(err)
				}
			}
			write("api: {active_provider: deepseek, api_key: project-key, kimi_key: project-kimi, ollama_base_url: 'http://project.invalid'}\n")
			loadRawConfig(t, path, "api: {active_provider: glm, api_key: user-key, kimi_key: user-kimi}\nmodel: {name: glm-5.4}\n"+trustHere(t))
			project, _ = filepath.Abs(project)

			tui := load(t, path)
			if tui.API.LegacyKeyFor("deepseek") != "project-key" || tui.API.KimiKey != "project-kimi" {
				t.Fatal("the project's keys are not in effect")
			}
			tui = toggleBell(t, tui)
			// An explicit login inside the project is the user's own choice.
			tui.API.SetProviderKey("glm", "new-glm")
			tui = toggleBell(t, tui)
			if err := os.Remove(project); err != nil {
				t.Fatal(err)
			}
			got := startConfig(t, path)
			if got.API.LegacyKeyFor("glm") != "user-key" || got.API.LegacyKeyFor("deepseek") != "" ||
				got.API.KimiKey != "user-kimi" || got.API.OllamaBaseURL != "" || got.API.GLMKey != "new-glm" || got.Model.Provider != "glm" {
				t.Fatal("project credentials reached the user config")
			}
		})
	}
}

func TestProjectProviderKeepsUserKeyOwnerOnSave(t *testing.T) {
	path := isolateConfigEnv(t)
	if err := os.MkdirAll(".gokin", 0755); err != nil {
		t.Fatal(err)
	}
	project := filepath.Join(".gokin", "config.yaml")
	if err := os.WriteFile(project, []byte("api: {active_provider: deepseek}\nmodel: {preset: ollama}\ncontext: {model_windows: null}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	loadRawConfig(t, path, "api: {active_provider: glm, api_key: user-key}\nmodel: {provider: glm, name: glm-5.4, max_output_tokens: 60000, temperature: 0.9}\ncontext: {model_windows: {\"glm/glm-5.4\": 500000}}\n"+trustHere(t))
	toggleBell(t, startConfig(t, path))
	if err := os.Remove(project); err != nil {
		t.Fatal(err)
	}
	got := startConfig(t, path)
	if got.API.LegacyKeyFor("glm") != "user-key" || got.Model.Name != "glm-5.4" || got.Model.MaxOutputTokens != 60000 || got.Model.Temperature != 0.9 {
		t.Fatalf("project preset saved globally: %s %d %v", got.Model.Name, got.Model.MaxOutputTokens, got.Model.Temperature)
	}
	if got.Context.ModelWindows["glm/glm-5.4"] != 500000 {
		t.Fatal("an empty project map removed the user's context windows")
	}
}

func TestSettingsSaveKeepsLogoutFromAnotherProcess(t *testing.T) {
	path := isolateConfigEnv(t)
	loadRawConfig(t, path, "api: {active_provider: glm, api_key: old, kimi_key: k}\nmodel: {provider: glm, name: glm-5.4}\n")
	tui, other := startConfig(t, path), startConfig(t, path)
	other.API.ForgetProviderKey("glm")
	other.SelectProvider(GetProvider("kimi"))
	if err := other.Save(); err != nil {
		t.Fatal(err)
	}
	tui = toggleBell(t, tui)
	// Even a new selection made here does not bring the removed key back.
	tui.SelectProvider(GetProvider("deepseek"))
	if err := tui.Save(); err != nil {
		t.Fatal(err)
	}
	if got := startConfig(t, path); got.API.APIKey != "" || got.API.KimiKey != "k" || got.API.ActiveProvider != "deepseek" {
		t.Fatal("a removed key was saved again")
	}
}

func TestLogoutRemovesKeySavedByAnotherProcess(t *testing.T) {
	for name, forget := range map[string]func(*APIConfig){
		"provider": func(api *APIConfig) { api.ForgetProviderKey("kimi") },
		"all":      func(api *APIConfig) { api.ForgetAllKeys() },
	} {
		t.Run(name, func(t *testing.T) {
			path := isolateConfigEnv(t)
			loadRawConfig(t, path, "api: {active_provider: glm, glm_key: g}\nmodel: {provider: glm, name: glm-5.4}\n")
			tui, other := startConfig(t, path), startConfig(t, path)
			other.API.SetProviderKey("kimi", "k")
			if err := other.Save(); err != nil {
				t.Fatal(err)
			}
			forget(&tui.API)
			for range 2 {
				tui = toggleBell(t, tui)
				if got := startConfig(t, path); got.API.KimiKey != "" || (got.API.GLMKey == "") != (name == "all") {
					t.Fatal("logout did not reach the file")
				}
			}
			// The logout is done: a later login elsewhere is newer.
			other.API.SetProviderKey("kimi", "k2")
			if err := other.Save(); err != nil {
				t.Fatal(err)
			}
			toggleBell(t, tui)
			if got := startConfig(t, path); got.API.KimiKey != "k2" {
				t.Fatal("an old logout removed a newer key")
			}
		})
	}
}

func TestSettingsSaveKeepsLimitsOfNewerSelection(t *testing.T) {
	path := isolateConfigEnv(t)
	loadRawConfig(t, path, "api: {active_provider: ollama, glm_key: g}\nmodel: {provider: ollama, name: qwen3:8b, max_output_tokens: 4096, temperature: 0.7}\n")
	tui, other := startConfig(t, path), startConfig(t, path)
	other.SelectProvider(GetProvider("glm"))
	other.Model.SelectName("glm-5.4")
	other.Model.MaxOutputTokens, other.Model.Temperature = 65536, 1
	if err := other.Save(); err != nil {
		t.Fatal(err)
	}
	toggleBell(t, tui)
	if got := startConfig(t, path); got.Model.Name != "glm-5.4" || got.Model.MaxOutputTokens != 65536 || got.Model.Temperature != 1 {
		t.Fatalf("mixed selection: %s %d %v", got.Model.Name, got.Model.MaxOutputTokens, got.Model.Temperature)
	}
}

func TestSaveModelSelectionLabelsKeyWithEmptyOwner(t *testing.T) {
	for _, label := range []string{`""`, "null", "~"} {
		path := isolateConfigEnv(t)
		loadRawConfig(t, path, "api: {active_provider: glm, api_key: owned, legacy_key_provider: "+label+"}\nmodel: {provider: glm}\n")
		if _, err := SaveModelSelection(path, "deepseek", "deepseek-v4-pro", nil); err != nil {
			t.Fatal(err)
		}
		if got := startConfig(t, path); got.API.LegacyKeyFor("deepseek") != "" || got.API.LegacyKeyFor("glm") != "owned" {
			t.Fatalf("label %s: key moved to the new provider", label)
		}
	}
}

func TestSettingsSaveKeepsOwnerOfReplacedKey(t *testing.T) {
	path := isolateConfigEnv(t)
	loadRawConfig(t, path, "api: {active_provider: glm, api_key: old}\nmodel: {provider: glm}\n")
	tui := startConfig(t, path)
	if err := os.WriteFile(path, []byte("api: {active_provider: deepseek, api_key: replaced}\nmodel: {provider: deepseek}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	tui.SelectProvider(GetProvider("kimi")) // the selection is ours, the key is theirs
	if err := tui.Save(); err != nil {
		t.Fatal(err)
	}
	if got := startConfig(t, path); got.API.ActiveProvider != "kimi" || got.API.LegacyKeyFor("deepseek") != "replaced" || got.API.LegacyKeyFor("glm") != "" {
		t.Fatal("a replaced api_key moved to another provider")
	}
}
