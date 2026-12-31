package commands

import (
	"strings"
	"testing"

	"gokin/internal/config"
)

func TestKimiModelSwitchAndCredentialRotation(t *testing.T) {
	a := newModelApp("glm", "glm-5.3-flash")
	a.cfg.Model.CustomBaseURL = "https://previous.invalid"
	a.cfg.Model.Preset = "glm"
	a.cfg.API.KimiKey = "test-kimi-credential"
	out, err := (&ModelCommand{}).Execute(t.Context(), []string{"k3.1-pro"}, a)
	if err != nil || a.applied == nil || a.applied.Model.Name != "k3.1-pro" || a.applied.Model.Provider != "kimi" || a.applied.Model.CustomBaseURL != "" || a.applied.Model.Preset != "" || a.applied.API.Backend != "kimi" || a.clearCalls != 1 {
		t.Fatalf("cross-provider choice: %s, %v", out, err)
	}
	b := newAuthApp(a.applied)
	if got, err := (&LoginCommand{}).Execute(t.Context(), []string{"kimi"}, b); err != nil || got != LoginKeyMarker+"kimi" {
		t.Fatalf("masked input unavailable: %s, %v", got, err)
	}
	rotated := "test-kimi-replacement-credential"
	got, err := (&LoginCommand{}).Execute(t.Context(), []string{"kimi", rotated}, b)
	if err != nil || b.applied == nil || b.applied.API.KimiKey != rotated || strings.Contains(got, rotated) || b.applied.Model.Name != "k3.1-pro" || b.clearCalls != 0 {
		t.Fatalf("login did not preserve model or mask key: %v", err)
	}
}

func TestKimiModelAndEffortCommands(t *testing.T) {
	m := newModelApp("kimi", config.DefaultKimiModel)
	for _, tc := range []struct{ arg, want string }{{"list", "k3.1-pro-highspeed"}, {"pro", "k3.1-pro"}, {"k3.1-pro-highspeed", "k3.1-pro-highspeed"}} {
		out, err := (&ModelCommand{}).Execute(t.Context(), []string{tc.arg}, m)
		if err != nil || !strings.Contains(out, tc.want) || m.clearCalls != 0 {
			t.Fatalf("%s: %q, %v", tc.arg, out, err)
		}
	}
	cfg := config.DefaultConfig()
	cfg.SelectProvider(config.GetProvider("kimi"))
	cfg.Model.Name = "k3.1-pro"
	a := newThinkingApp(cfg)
	out, err := (&ThinkingCommand{}).Execute(t.Context(), []string{"off"}, a)
	if err != nil || !strings.Contains(out, "always on") || !strings.Contains(out, "effort: low") {
		t.Fatalf("off policy: %s, %v", out, err)
	}
	out, err = (&EffortCommand{}).Execute(t.Context(), []string{"max"}, a)
	if err != nil || a.applied.Model.ReasoningEffort != "max" {
		t.Fatalf("max: %s, %v", out, err)
	}
}

func TestOllamaKimiTagStaysLocal(t *testing.T) {
	a := newModelApp("ollama", "llama3.2")
	a.cfg.Model.CustomBaseURL = "http://127.0.0.1:1"
	out, err := (&ModelCommand{}).Execute(t.Context(), []string{"kimi-k2:latest"}, a)
	if err != nil || a.applied == nil || a.applied.Model.Provider != "ollama" || a.applied.Model.Name != "kimi-k2:latest" || a.clearCalls != 0 || !strings.Contains(out, "Not verified") {
		t.Fatalf("local tag: %s, %v", out, err)
	}
}
