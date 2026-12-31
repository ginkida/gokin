package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRuntimeModelSelectionDoesNotLeakOnSettingsSave(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	t.Setenv("GOKIN_PROVIDER_HEALTH_FILE", filepath.Join(t.TempDir(), "health.json"))
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("GOKIN_MODEL", "k3.1-pro")
	t.Setenv("GOKIN_BACKEND", "")
	t.Setenv("GOKIN_KIMI_KEY", "test-environment-key")
	if err := os.WriteFile(path, []byte(`api: {active_provider: glm, backend: glm}
model: {name: glm-5.4, provider: glm, custom_base_url: "https://glm.invalid", reasoning_effort: max}
context: {max_input_tokens: 120000, model_windows: {"kimi/k3.1-pro": 262144}}
session: {enabled: true, auto_load: true}
`), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadFrom(path)
	if err != nil {
		t.Fatal(err)
	}
	finish := cfg.TrackRunOverrides()
	cfg.Model.CustomBaseURL = "https://temporary.invalid"
	cfg.Model.ReasoningEffort = "low"
	cfg.Context.RuntimeWindow = 64000
	cfg.Session.Enabled, cfg.Session.AutoLoad = false, false
	finish()
	t.Setenv("GOKIN_MODEL", "")
	t.Setenv("GOKIN_KIMI_KEY", "")
	cfg.UI.LastSeenVersion = "test"
	if err := cfg.Clone().Save(); err != nil {
		t.Fatal(err)
	}
	stored, err := LoadFrom(path)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Model.Name != "glm-5.4" || stored.API.GetActiveProvider() != "glm" ||
		stored.Model.CustomBaseURL != "https://glm.invalid" || stored.Model.ReasoningEffort != "max" ||
		!stored.Session.Enabled || !stored.Session.AutoLoad || stored.UI.LastSeenVersion != "test" ||
		stored.Context.InputWindow("kimi", "k3.1-pro") != 262144 || stored.API.KimiKey != "" {
		t.Fatal("saving onboarding state wrote a temporary override")
	}
	if cfg.Model.Name != "k3.1-pro" || cfg.Model.CustomBaseURL != "https://temporary.invalid" || cfg.Session.Enabled || cfg.Context.InputWindow("kimi", "k3.1-pro") != 64000 {
		t.Fatal("saving changed the active configuration")
	}
	candidate := cfg.Clone()
	candidate.Model.SelectName("k3.2-flash")
	candidate.Model.ReasoningEffort = "auto"
	candidate.CommitPreferenceChanges(cfg)
	if err := candidate.Save(); err != nil {
		t.Fatal(err)
	}
	next, err := LoadFrom(path)
	if err != nil {
		t.Fatal(err)
	}
	if next.Model.Name != "k3.2-flash" || next.API.GetActiveProvider() != "kimi" ||
		next.Model.CustomBaseURL != "" || next.Model.ReasoningEffort != "auto" {
		t.Fatal("explicit model or effort change was lost or gained a temporary endpoint")
	}
	reselected := candidate.Clone()
	reselected.Model.SelectName("k3.1-pro")
	reselected.Model.ReasoningEffort = "low"
	reselected.CommitPreferenceChanges(candidate)
	if err := reselected.Save(); err != nil {
		t.Fatal(err)
	}
	next, err = LoadFrom(path)
	if err != nil || next.Model.Name != "k3.1-pro" || next.Model.ReasoningEffort != "low" || next.Model.CustomBaseURL != "" {
		t.Fatal("reselecting the original CLI model or effort restored the old provider")
	}
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}
	next, err = LoadFrom(path)
	if err != nil || next.Model.Name != "glm-5.4" || next.Model.CustomBaseURL != "https://glm.invalid" {
		t.Fatal("changes to a staged clone changed the original launch preferences")
	}
}
