package app

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"gokin/internal/config"
)

func TestSettingChangeKeepsModelSelectedInAnotherTerminal(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	t.Chdir(t.TempDir())
	t.Setenv("GOKIN_MODEL", "")
	t.Setenv("GOKIN_BACKEND", "")
	if err := os.WriteFile(path, []byte("api: {active_provider: glm, glm_key: g}\nmodel: {provider: glm, name: glm-5.4}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadFrom(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := config.NormalizeConfig(cfg); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a := &App{config: cfg, ctx: ctx}

	window := 262144
	if _, err := config.SaveModelSelection(path, "kimi", config.KimiProModel, &window); err != nil {
		t.Fatal(err)
	}
	for _, bell := range []bool{!cfg.UI.Bell, cfg.UI.Bell} {
		candidate := a.config.Clone()
		candidate.UI.Bell = bell
		if err := a.applyUIConfigForSetting(candidate, "bell"); err != nil {
			t.Fatal(err)
		}
		if err := a.PersistCurrentConfig(); err != nil {
			t.Fatal(err)
		}
		got, err := config.LoadFrom(path)
		if err != nil {
			t.Fatal(err)
		}
		if got.UI.Bell != bell || got.API.ActiveProvider != "kimi" || got.Model.Name != config.KimiProModel ||
			got.Context.InputWindow("kimi", config.KimiProModel) != window {
			t.Fatalf("bell=%v provider=%s model=%s", got.UI.Bell, got.API.ActiveProvider, got.Model.Name)
		}
		if a.config.Model.Name != "glm-5.4" {
			t.Fatal("the running session changed its model")
		}
	}
}
