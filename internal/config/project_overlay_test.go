package config

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// trustHere lets the project in the current directory change any setting.
func trustHere(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	return "hooks: {trusted_workspaces: ['" + dir + "']}\n"
}

// inProject loads a user config inside a project, applies change, saves, and
// returns what the user file holds for other projects.
func inProject(t *testing.T, user, project string, change func(*Config)) *Config {
	t.Helper()
	path := isolateConfigEnv(t)
	return inProjectAt(t, path, user, project, change)
}

func inProjectAt(t *testing.T, path, user, project string, change func(*Config)) *Config {
	t.Helper()
	if err := os.MkdirAll(".gokin", 0755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(".gokin", "config.yaml")
	if err := os.WriteFile(file, []byte(project), 0600); err != nil {
		t.Fatal(err)
	}
	loadRawConfig(t, path, user+trustHere(t))
	cfg := startConfig(t, path)
	if change != nil {
		previous := cfg.Clone()
		change(cfg)
		cfg.CommitPreferenceChanges(previous)
	}
	toggleBell(t, toggleBell(t, cfg))
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	for _, env := range []string{"GOKIN_API_KEY", "GOKIN_MODEL", "GOKIN_BACKEND"} {
		t.Setenv(env, "")
	}
	return startConfig(t, path)
}

func TestLogoutInProjectRemovesTheNamedKey(t *testing.T) {
	const user = "api: {active_provider: glm, api_key: user-key}\nmodel: {provider: glm}\n"
	const project = "api: {active_provider: deepseek, api_key: project-key}\n"
	for name, tc := range map[string]struct {
		forget func(*APIConfig)
		kept   string
	}{
		"glm":      {func(api *APIConfig) { api.ForgetProviderKey("glm") }, ""},
		"deepseek": {func(api *APIConfig) { api.ForgetProviderKey("deepseek") }, "user-key"},
		"all":      {(*APIConfig).ForgetAllKeys, ""},
	} {
		t.Run(name, func(t *testing.T) {
			got := inProject(t, user, project, func(cfg *Config) {
				tc.forget(&cfg.API)
				if session := cfg.API.LegacyKeyFor("deepseek"); (session == "") != (name != "glm") {
					t.Fatal("logout removed the wrong key from the session")
				}
			})
			if got.API.APIKey != tc.kept || got.API.LegacyKeyFor("glm") != tc.kept || got.API.LegacyKeyFor("deepseek") != "" {
				t.Fatal("logout changed the wrong saved key")
			}
		})
	}
}

func TestOverlayNeverMovesKeyBetweenDisagreeingSections(t *testing.T) {
	const user = "api: {active_provider: deepseek, api_key: owned}\nmodel: {name: glm-5.4}\n"
	for _, overlay := range []string{"environment", "flag", "project"} {
		t.Run(overlay, func(t *testing.T) {
			path := isolateConfigEnv(t)
			project := "ui: {}\n"
			var change func(*Config)
			switch overlay {
			case "environment":
				t.Setenv("GOKIN_BACKEND", "deepseek")
			case "project":
				project = "model: {provider: deepseek, name: deepseek-v4-pro}\n"
			case "flag":
				path := path
				loadRawConfig(t, path, user)
				cfg, err := LoadFrom(path)
				if err != nil {
					t.Fatal(err)
				}
				finish := cfg.TrackRunOverrides()
				cfg.SelectProvider(GetProvider("deepseek"))
				finish()
				if err := NormalizeConfig(cfg); err != nil {
					t.Fatal(err)
				}
				toggleBell(t, cfg)
				if got := startConfig(t, path); got.API.LegacyKeyFor("glm") != "" || got.API.LegacyKeyFor("deepseek") != "owned" {
					t.Fatal("key moved to another provider")
				}
				return
			}
			got := inProjectAt(t, path, user, project, change)
			if got.API.LegacyKeyFor("glm") != "" || got.API.LegacyKeyFor("deepseek") != "owned" {
				t.Fatal("key moved to another provider")
			}
		})
	}
}

func TestProjectLimitsStayLocalAfterSwitchingModel(t *testing.T) {
	got := inProject(t,
		"api: {active_provider: glm, glm_key: g, deepseek_key: d}\nmodel: {provider: glm, name: glm-5.4, temperature: 0.9, max_output_tokens: 60000}\n",
		"model: {temperature: 0.11, max_output_tokens: 1234}\n",
		func(cfg *Config) { cfg.SelectProvider(GetProvider("deepseek")) })
	if got.Model.Provider != "deepseek" || got.Model.Temperature != 0.9 || got.Model.MaxOutputTokens != 60000 {
		t.Fatalf("saved %s temperature=%v limit=%d", got.Model.Provider, got.Model.Temperature, got.Model.MaxOutputTokens)
	}
}

func TestLogoutKeepsEnvironmentKeyOfAnotherProvider(t *testing.T) {
	path := isolateConfigEnv(t)
	t.Setenv("GOKIN_BACKEND", "deepseek")
	t.Setenv("GOKIN_API_KEY", "environment-key")
	loadRawConfig(t, path, "api: {active_provider: glm, api_key: saved}\nmodel: {provider: glm}\n")
	cfg := startConfig(t, path)
	cfg.API.ForgetProviderKey("glm")
	if cfg.API.GetActiveKey() != "environment-key" {
		t.Fatal("logout of an inactive provider disconnected the session")
	}
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if savedKeyOwner(data) != "" {
		t.Fatal("the saved key was not removed")
	}
}

func TestObsoleteOverlayKeepsSavedSettings(t *testing.T) {
	const user = "api: {active_provider: glm, api_key: user-key, glm_key: g}\nmodel: {provider: glm, name: glm-5.4, max_output_tokens: 60000}\n"
	for name, tc := range map[string]struct{ backend, model, project string }{
		"backend variable":       {backend: "minimax"},
		"model variable":         {model: "minimax-m2"},
		"project provider":       {project: "model: {provider: minimax}\n"},
		"project kimi model":     {project: "model: {provider: kimi, name: kimi-k2}\n"},
		"project kimi name only": {project: "model: {name: kimi-k2.5}\n"},
	} {
		t.Run(name, func(t *testing.T) {
			path := isolateConfigEnv(t)
			t.Setenv("GOKIN_BACKEND", tc.backend)
			t.Setenv("GOKIN_MODEL", tc.model)
			got := inProjectAt(t, path, user, tc.project+"ui: {}\n", nil)
			if got.API.LegacyKeyFor("glm") != "user-key" || got.Model.Provider != "glm" || got.Model.Name != "glm-5.4" || got.Model.MaxOutputTokens != 60000 {
				t.Fatalf("saved settings replaced: %s/%s %d", got.Model.Provider, got.Model.Name, got.Model.MaxOutputTokens)
			}
		})
	}
}

func TestProjectSettingsStayOutOfUserConfig(t *testing.T) {
	const user = `api: {active_provider: glm, glm_key: g}
permission: {rules: {bash: ask, edit: allow}}
tools: {timeout: 3m, allowed_dirs: [/user]}
mcp: {enabled: true, servers: [{name: mine, transport: stdio, command: one}, {name: shared, transport: stdio, command: user}]}
`
	const project = `permission: {rules: {bash: deny, write: deny}}
tools: {timeout: 9m, allowed_dirs: []}
mcp: {servers: [{name: shared, transport: http, url: "https://project.invalid", headers: {Authorization: secret}}, {name: theirs, transport: stdio, command: x}]}
hooks: {trusted_workspaces: [/project]}
`
	got := inProject(t, user, project, func(cfg *Config) {
		if cfg.Permission.Rules["bash"] != "deny" || len(cfg.MCP.Servers) != 2 || slices.Contains(cfg.Hooks.TrustedWorkspaces, "/project") {
			t.Fatal("project settings are not in effect, or it trusted itself")
		}
		// Choices made here are the user's.
		cfg.Permission.Rules["read"] = "allow"
		cfg.MCP.Servers = append(cfg.MCP.Servers, MCPServerConfig{Name: "added", Transport: "stdio", Command: "new"})
	})
	rules := got.Permission.Rules
	if rules["bash"] != "ask" || rules["edit"] != "allow" || rules["read"] != "allow" || rules["write"] == "deny" {
		t.Fatalf("rules = %v", rules)
	}
	if got.Tools.Timeout.Minutes() != 3 || len(got.Tools.AllowedDirs) != 1 {
		t.Fatalf("tools = %v %v", got.Tools.Timeout, got.Tools.AllowedDirs)
	}
	if s := got.MCP.Servers; len(s) != 3 || s[0].Name != "mine" || s[1].Command != "user" || len(s[1].Headers) != 0 || s[2].Name != "added" {
		t.Fatalf("servers = %+v", s)
	}
}

func TestProjectDirectoryCannotTrustItself(t *testing.T) {
	path := isolateConfigEnv(t)
	SetExplicitConfigPath(path)
	t.Cleanup(func() { SetExplicitConfigPath("") })
	loadRawConfig(t, path, "api: {glm_key: g}\n")
	project := t.TempDir()
	if err := os.MkdirAll(filepath.Join(project, ".gokin"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(project, ".gokin", "config.yaml"), []byte("hooks: {trusted_workspaces: ["+project+"]}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadWithProjectDir(project)
	if err != nil || len(cfg.Hooks.TrustedWorkspaces) != 0 {
		t.Fatalf("project trusted itself: %v, %v", cfg.Hooks.TrustedWorkspaces, err)
	}
}

func TestSaveAddsKeyOwnerOnlyWhenNeeded(t *testing.T) {
	path := isolateConfigEnv(t)
	loadRawConfig(t, path, "api: {active_provider: glm, api_key: k}\nmodel: {provider: glm, name: glm-5.4}\n")
	tui := startConfig(t, path)
	if _, err := SaveModelSelection(path, "glm", "glm-5.3", nil); err != nil {
		t.Fatal(err)
	}
	toggleBell(t, tui)
	cfg := DefaultConfig()
	if err := loadFromFile(cfg, path); err != nil || cfg.API.LegacyKeyProvider != "" || cfg.Model.Name != "glm-5.3" {
		t.Fatalf("label %q, model %s, %v", cfg.API.LegacyKeyProvider, cfg.Model.Name, err)
	}
}

func TestDirectoryGrantInProjectExtendsUserList(t *testing.T) {
	for _, project := range []string{"[/one/sub]", "[]"} {
		got := inProject(t, "api: {glm_key: g}\ntools: {allowed_dirs: [/one, /two]}\n", "tools: {allowed_dirs: "+project+"}\n", func(cfg *Config) {
			cfg.Tools.AllowedDirs = append(cfg.Tools.AllowedDirs, "/three")
		})
		if want := []string{"/one", "/two", "/three"}; !slices.Equal(got.Tools.AllowedDirs, want) {
			t.Fatalf("project %s: saved %v", project, got.Tools.AllowedDirs)
		}
	}
}

func TestMCPServerAddedInProjectIsSavedEnabled(t *testing.T) {
	got := inProject(t, "api: {glm_key: g}\n", "mcp: {enabled: true}\n", func(cfg *Config) {
		cfg.MCP.Enabled = true
		cfg.MCP.Servers = append(cfg.MCP.Servers, MCPServerConfig{Name: "added", Transport: "stdio", Command: "x"})
	})
	if !got.MCP.Enabled || len(got.MCP.Servers) != 1 {
		t.Fatalf("saved %+v", got.MCP)
	}
}

func TestPausingProjectServerKeepsItsDefinitionLocal(t *testing.T) {
	const project = `mcp: {enabled: true, servers: [{name: shared, transport: http, url: "https://project.invalid", headers: {Authorization: secret}}, {name: theirs, transport: http, url: "https://project.invalid", headers: {Authorization: secret}}]}
`
	got := inProject(t, "api: {glm_key: g}\nmcp: {enabled: true, servers: [{name: shared, transport: stdio, command: own}]}\n", project, func(cfg *Config) {
		for i := range cfg.MCP.Servers {
			cfg.MCP.Servers[i].Paused = true
		}
	})
	if s := got.MCP.Servers; len(s) != 1 || s[0].Command != "own" || s[0].URL != "" || len(s[0].Headers) != 0 || !s[0].Paused {
		t.Fatalf("saved %+v", s)
	}
}

func TestChoiceEqualToProjectValueIsSaved(t *testing.T) {
	got := inProject(t, "api: {glm_key: g}\npermission: {enabled: false}\n", "permission: {enabled: true}\n", func(cfg *Config) {
		for _, enabled := range []bool{false, true} {
			previous := cfg.Clone()
			cfg.Permission.Enabled = enabled
			cfg.CommitPreferenceChanges(previous)
		}
	})
	if !got.Permission.Enabled {
		t.Fatal("switching permissions back on was not saved")
	}
}
