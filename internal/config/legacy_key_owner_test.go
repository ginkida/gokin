package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func isolateConfigEnv(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
	for _, p := range Providers {
		for _, env := range p.EnvVars {
			t.Setenv(env, "")
		}
	}
	for _, key := range []string{"GOKIN_API_KEY", "GOKIN_MODEL", "GOKIN_BACKEND"} {
		t.Setenv(key, "")
	}
	t.Chdir(dir)
	return filepath.Join(dir, "config.yaml")
}

func loadRawConfig(t *testing.T, path, raw string) *Config {
	t.Helper()
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadFrom(path)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestLegacyKeyStaysWithItsProviderWhenSectionsDisagree(t *testing.T) {
	for _, tc := range []struct{ name, api, model, owner, active string }{
		{"provider", "active_provider: glm", "provider: deepseek", "glm", "deepseek"},
		{"preset", "active_provider: GLM", "preset: deepseek", "glm", "deepseek"},
		{"name", "active_provider: glm", "name: deepseek-v4-pro", "glm", "deepseek"},
		{"backend alias", "backend: deepseek", "provider: glm", "deepseek", "glm"},
		{"model owns an unlabelled key", "backend: glm", "provider: deepseek", "deepseek", "deepseek"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := isolateConfigEnv(t)
			raw := "api: {" + tc.api + ", api_key: owned-key}\nmodel: {" + tc.model + "}\n"
			check := func(stage string, cfg *Config) {
				t.Helper()
				for _, p := range Providers {
					want := ""
					if p.Name == tc.owner {
						want = "owned-key"
					}
					if got := cfg.API.LegacyKeyFor(p.Name); got != want {
						t.Fatalf("%s: %s received %q, want %q", stage, p.Name, got, want)
					}
				}
			}

			cfg := loadRawConfig(t, path, raw)
			MigrateConfig(cfg)
			if err := NormalizeConfig(cfg); err != nil {
				t.Fatal(err)
			}
			if cfg.API.ActiveProvider != tc.active {
				t.Fatalf("active = %q", cfg.API.ActiveProvider)
			}
			check("normalize", cfg)
			if err := cfg.Save(); err != nil {
				t.Fatal(err)
			}
			saved, err := LoadFrom(path)
			if err != nil {
				t.Fatal(err)
			}
			check("saved", saved)

			// Selecting a provider before normalization must agree on the owner.
			for _, target := range []string{tc.active, "kimi"} {
				cfg = loadRawConfig(t, path, raw)
				cfg.SelectProvider(GetProvider(target))
				check("select "+target, cfg)

				loadRawConfig(t, path, raw)
				if _, err := SaveModelSelection(path, target, GetProvider(target).DefaultModel, nil); err != nil {
					t.Fatal(err)
				}
				if cfg, err = LoadFrom(path); err != nil {
					t.Fatal(err)
				}
				check("models use "+target, cfg)
			}
		})
	}
}

func TestProjectConfigCannotReownUserLegacyKey(t *testing.T) {
	path := isolateConfigEnv(t)
	if err := os.MkdirAll(".gokin", 0755); err != nil {
		t.Fatal(err)
	}
	project := filepath.Join(".gokin", "config.yaml")
	user := "api: {active_provider: glm, api_key: user-key}\n"
	if err := os.WriteFile(project, []byte("api: {active_provider: deepseek}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := loadRawConfig(t, path, user+trustHere(t))
	if cfg.API.LegacyKeyFor("deepseek") != "" || cfg.API.LegacyKeyFor("glm") != "user-key" {
		t.Fatal("project config moved the user's key to another provider")
	}
	if err := os.WriteFile(project, []byte("api: {active_provider: deepseek, api_key: project-key}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if cfg = loadRawConfig(t, path, user); cfg.API.LegacyKeyFor("deepseek") != "" || cfg.API.LegacyKeyFor("glm") != "user-key" {
		t.Fatal("an untrusted project replaced the user's key")
	}
	if cfg = loadRawConfig(t, path, user+trustHere(t)); cfg.API.LegacyKeyFor("deepseek") != "project-key" {
		t.Fatal("project's own key is unusable")
	}
	if cfg = loadRawConfig(t, path, "api: {active_provider: deepseek, legacy_key_provider: glm, api_key: user-key}\n"+trustHere(t)); cfg.API.LegacyKeyFor("deepseek") != "project-key" || cfg.API.LegacyKeyFor("glm") != "" {
		t.Fatal("the user's label was applied to the project's key")
	}
	if err := os.WriteFile(project, []byte("api: {active_provider: deepseek, legacy_key_provider: deepseek}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{user, "api: {active_provider: deepseek, legacy_key_provider: glm, api_key: user-key}\n"} {
		if cfg = loadRawConfig(t, path, raw); cfg.API.LegacyKeyFor("deepseek") != "" || cfg.API.LegacyKeyFor("glm") != "user-key" {
			t.Fatal("project label re-owned the user's key")
		}
	}
}

func TestBackendEnvironmentKeepsLegacyKeyOwner(t *testing.T) {
	path := isolateConfigEnv(t)
	t.Setenv("GOKIN_BACKEND", "glm")
	cfg := loadRawConfig(t, path, "api: {backend: deepseek, api_key: owned-key}\nmodel: {provider: glm}\n")
	if err := NormalizeConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.API.LegacyKeyFor("glm") != "" || cfg.API.LegacyKeyFor("deepseek") != "owned-key" {
		t.Fatal("GOKIN_BACKEND moved the key to another provider")
	}
}

func TestLegacyKimiModelMigration(t *testing.T) {
	for _, tc := range []struct{ name, raw, env, provider, model string }{
		{"platform id without kimi key", "api: {glm_key: g}\nmodel: {name: kimi-k2.6}", "", "glm", DefaultGLMModel},
		{"moonshot id without kimi key", "api: {glm_key: g}\nmodel: {name: moonshot-v1-128k}", "", "glm", DefaultGLMModel},
		{"catalog id without kimi key", "api: {glm_key: g}\nmodel: {name: k3}", "", "glm", DefaultGLMModel},
		{"labelled legacy glm key", "api: {active_provider: glm, api_key: g}\nmodel: {name: kimi-for-coding}", "", "glm", DefaultGLMModel},
		{"unlabelled key is not glm's", "api: {api_key: x}\nmodel: {name: k3}", "", "kimi", "k3"},
		{"current id keeps kimi", "api: {glm_key: g}\nmodel: {name: k3.1-pro}", "", "kimi", KimiProModel},
		{"explicit provider keeps kimi", "api: {glm_key: g}\nmodel: {provider: kimi, name: k3}", "", "kimi", "k3"},
		{"kimi key replaces retired id", "api: {glm_key: g, kimi_key: k}\nmodel: {name: kimi-k2.5}", "", "kimi", DefaultKimiModel},
		{"kimi env key keeps kimi", "api: {glm_key: g}\nmodel: {name: kimi-k2-thinking}", "env-kimi", "kimi", DefaultKimiModel},
		{"kimi key keeps catalog id", "api: {glm_key: g, kimi_key: k}\nmodel: {name: kimi-for-coding}", "", "kimi", "kimi-for-coding"},
		{"saved kimi selection", "api: {active_provider: kimi, kimi_key: k}\nmodel: {provider: kimi, name: kimi-k2.6}", "", "kimi", DefaultKimiModel},
		{"gateway untouched", "api: {glm_key: g, kimi_key: k}\nmodel: {name: kimi-k2.6, custom_base_url: 'https://gateway.invalid'}", "", "kimi", "kimi-k2.6"},
		{"local tag untouched", "api: {active_provider: ollama, glm_key: g}\nmodel: {name: kimi-k2.6}", "", "ollama", "kimi-k2.6"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := isolateConfigEnv(t)
			t.Setenv("GOKIN_KIMI_KEY", tc.env)
			cfg := loadRawConfig(t, path, tc.raw)
			MigrateConfig(cfg)
			if err := NormalizeConfig(cfg); err != nil {
				t.Fatal(err)
			}
			if cfg.Model.Provider != tc.provider || cfg.Model.Name != tc.model {
				t.Fatalf("got %s/%s, want %s/%s", cfg.Model.Provider, cfg.Model.Name, tc.provider, tc.model)
			}
			if tc.provider == "glm" && cfg.API.GetActiveKey() != "g" {
				t.Fatal("GLM key unavailable after migration")
			}
		})
	}

	// An unlabelled key saved beside a Kimi model must not follow to GLM.
	path := isolateConfigEnv(t)
	cfg := loadRawConfig(t, path, "api: {glm_key: g, api_key: old-kimi}\nmodel: {name: k3}")
	if cfg.API.LegacyKeyFor("glm") != "" || cfg.API.GetActiveKey() != "g" {
		t.Fatal("legacy key was handed to GLM")
	}
	// A model requested for this run reports its own error instead.
	t.Setenv("GOKIN_MODEL", "kimi-k2.6")
	if cfg = loadRawConfig(t, path, "api: {glm_key: g}"); cfg.ModelProvider() != "kimi" || cfg.Model.Name != "kimi-k2.6" {
		t.Fatalf("run override was replaced: %s/%s", cfg.ModelProvider(), cfg.Model.Name)
	}
}

func TestSaveModelSelectionAcceptsEmptySections(t *testing.T) {
	path := isolateConfigEnv(t)
	for _, raw := range []string{"api:\nmodel:\n", "api:\n  # glm_key: old\nmodel:\n  # name: old\nui:\n  bell: true\n", "api: ~\nmodel: null\n"} {
		loadRawConfig(t, path, raw)
		window := 200000
		if _, err := SaveModelSelection(path, "glm", GLMFlagshipModel, &window); err != nil {
			t.Fatalf("%q: %v", raw, err)
		}
		cfg, err := LoadFrom(path)
		if err != nil || cfg.Model.Name != GLMFlagshipModel || cfg.API.ActiveProvider != "glm" {
			t.Fatalf("%q: selection not saved: %v", raw, err)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(raw, "# name: old") && (!strings.Contains(string(data), "# name: old") || !strings.Contains(string(data), "# glm_key: old")) {
			t.Fatalf("comments lost:\n%s", data)
		}
	}
	loadRawConfig(t, path, "{}")
	if err := os.WriteFile(path, []byte("api: text\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := SaveModelSelection(path, "glm", GLMFlagshipModel, nil); err == nil {
		t.Fatal("a non-mapping section was overwritten")
	}
}
