package app

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"gokin/internal/config"
)

func TestApplyModelSelectionRejectsStaleTagOrProvider(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("GOKIN_PROVIDER_HEALTH_FILE", t.TempDir()+"/health.json")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/tags" {
			t.Errorf("unexpected lookup %q", r.URL.Path)
		}
		fmt.Fprint(w, `{"models":[{"name":"local:latest"}]}`)
	}))
	defer server.Close()
	cfg := config.DefaultConfig()
	cfg.SelectProvider(config.GetProvider("ollama"))
	cfg.Model.CustomBaseURL = server.URL
	cfg.Model.SelectName("local:latest")
	app := &App{config: cfg, ctx: context.Background()}
	if r := app.applyModelSelection("ollama", "gone:1b"); r.Success || r.ModelID != "local:latest" ||
		!strings.Contains(r.Message, "Reopen") {
		t.Fatalf("removed tag accepted: %+v", r)
	}
	cfg.SelectProvider(config.GetProvider("kimi"))
	cfg.Model.SelectName("k3.2-flash")
	if r := app.applyModelSelection("ollama", "k3.1-pro"); r.Success || r.ModelID != "k3.2-flash" ||
		!strings.Contains(r.Message, "Reopen") {
		t.Fatalf("stale local tag treated as a hosted selection: %+v", r)
	}
}

func TestApplyModelSelectionPreservesCurrentConfigWhenClientRebuildFails(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	cfg := config.DefaultConfig()
	oldModel := cfg.Model
	app := &App{config: cfg, ctx: context.Background()}

	result := app.applyModelSelection(cfg.ModelProvider(), "provider-that-does-not-exist/model")
	if result.Success || result.ModelID != oldModel.Name {
		t.Fatalf("failed switch result=%+v old=%q", result, oldModel.Name)
	}
	if !reflect.DeepEqual(cfg.Model, oldModel) {
		t.Fatalf("caller config mutated after rollback: got=%+v want=%+v", cfg.Model, oldModel)
	}
	if app.config.Model.Name != oldModel.Name || strings.Contains(app.config.Model.Provider, "does-not-exist") {
		t.Fatalf("app config retained failed selection: got=%+v previous=%+v", app.config.Model, oldModel)
	}
	if !strings.Contains(result.Message, "current model kept") {
		t.Fatalf("failed switch result lacks explanation: %q", result.Message)
	}
}

func TestApplyModelSelectionRejectsEmptyIDWithoutMutation(t *testing.T) {
	cfg := config.DefaultConfig()
	oldModel := cfg.Model
	app := &App{config: cfg, ctx: context.Background()}
	result := app.applyModelSelection(cfg.ModelProvider(), "  ")
	if result.Success || !reflect.DeepEqual(cfg.Model, oldModel) || !strings.Contains(result.Message, "empty") {
		t.Fatalf("empty model result=%+v config=%+v", result, cfg.Model)
	}
}
