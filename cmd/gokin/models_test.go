package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gokin/internal/app"
	"gokin/internal/chat"
	"gokin/internal/client"
	"gokin/internal/config"
	"gokin/internal/testkit"

	"github.com/charmbracelet/x/ansi"
)

func TestTerminalModelCatalogFitsNarrowTerminals(t *testing.T) {
	for _, width := range []int{48, 80, 120} {
		var out bytes.Buffer
		if err := renderTerminalCatalog(&out, modelCatalog(""), width); err != nil {
			t.Fatal(err)
		}
		for _, line := range strings.Split(out.String(), "\n") {
			if ansi.StringWidth(line) > width {
				t.Errorf("overflow at %d: %q", width, line)
			}
		}
		for _, want := range []string{
			"Kimi Code", "k3.1-pro-highspeed", "glm-5.4", "deepseek-flash", "Ollama", "gokin models use",
		} {
			if !strings.Contains(out.String(), want) {
				t.Errorf("missing %q from catalog at %d", want, width)
			}
		}
	}
}

func TestCLIProviderAndModelSelection(t *testing.T) {
	for _, tc := range []struct {
		provider, id, wantProvider, wantModel string
	}{
		{"kimi", "", "kimi", "k3.2-flash"},
		{"", "k3.1-pro", "kimi", "k3.1-pro"},
		{"kimi", "pro", "kimi", "k3.1-pro"},
		{"kimi", "k3.1-pro-highspeed", "kimi", "k3.1-pro-highspeed"},
		{"", "glm-5.4", "glm", "glm-5.4"},
		{"", "deepseek-flash", "deepseek", "deepseek-flash"},
		{"ollama", "kimi-k2:latest", "ollama", "kimi-k2:latest"},
		{"ollama", "k3.1-pro", "ollama", "k3.1-pro"},
		{"ollama", "glm-5.3-flash", "ollama", "glm-5.3-flash"},
	} {
		t.Run(tc.provider+"/"+tc.id, func(t *testing.T) {
			cfg := config.DefaultConfig()
			cfg.Model.Preset = "balanced"
			cfg.Model.CustomBaseURL = "https://previous.invalid/anthropic"
			if err := applyRuntimeOverrides(cfg, tc.provider, tc.id); err != nil {
				t.Fatal(err)
			}
			if err := config.NormalizeConfig(cfg); err != nil {
				t.Fatal(err)
			}
			if cfg.Model.Name != tc.wantModel || cfg.Model.Preset != "" || cfg.Model.Provider != tc.wantProvider || cfg.API.ActiveProvider != tc.wantProvider || cfg.API.Backend != tc.wantProvider {
				t.Fatalf("selection = %s/%s on %q, preset %q", cfg.Model.Provider, cfg.Model.Name, cfg.API.ActiveProvider, cfg.Model.Preset)
			}
			if (cfg.Model.CustomBaseURL != "") != (tc.wantProvider == "glm") {
				t.Fatalf("incorrect gateway retention for %s", tc.wantProvider)
			}
			err := applyRuntimeEffortOverride(cfg, "max")
			if (err == nil) != (tc.wantProvider == "glm" || tc.wantProvider == "kimi") {
				t.Fatalf("effort support: %v", err)
			}
		})
	}
	if err := applyRuntimeOverrides(config.DefaultConfig(), "deepseek", "k3.1-pro"); err == nil {
		t.Fatal("accepted Kimi model on DeepSeek")
	}
}

func TestCatalogMatchesProviderDefaults(t *testing.T) {
	defaults := map[string]int{}
	seen := map[string]bool{}
	var providers []string
	for _, item := range modelCatalog("") {
		if seen[item.ID] {
			t.Errorf("duplicate %s", item.ID)
		}
		seen[item.ID] = true
		if !slices.Contains(providers, item.Provider) {
			providers = append(providers, item.Provider)
		}
		if item.Default {
			defaults[item.Provider]++
		}
		if item.Provider != "ollama" && (item.MaxContext == 0 || !client.IsValidModel(item.ID)) {
			t.Errorf("invalid entry: %+v", item)
		}
		if config.DetectKnownProviderFromModel(item.ID) != item.Provider {
			t.Errorf("incorrect provider inference for %q", item.ID)
		}
	}
	if !slices.Equal(providers, []string{"glm", "deepseek", "kimi", "ollama"}) {
		t.Fatalf("providers=%v", providers)
	}
	for _, p := range providers {
		if defaults[p] != 1 {
			t.Fatalf("provider %s defaults: %d", p, defaults[p])
		}
	}
}

func newModelTestCLI(t *testing.T) (work, cfgPath string, setenv func(string, string), run func(...string) string) {
	t.Helper()
	work, state := testkit.ResolvedTempDir(t), testkit.ResolvedTempDir(t)
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cfgPath = filepath.Join(state, "config.yaml")
	env := os.Environ()
	for _, p := range config.Providers {
		for _, key := range p.EnvVars {
			env = replaceEnvironmentValue(env, key, "")
		}
	}
	for key, value := range map[string]string{
		"GOKIN_TEST_AGENT_CALLER_CLI": "1", "XDG_CONFIG_HOME": filepath.Join(state, "config"), "XDG_CACHE_HOME": filepath.Join(state, "cache"),
		"XDG_DATA_HOME": filepath.Join(state, "data"), "GOKIN_PROVIDER_HEALTH_FILE": filepath.Join(state, "health.json"),
		"CLAUDE_CONFIG_DIR": filepath.Join(state, "claude"), "GOKIN_API_KEY": "", "GOKIN_BACKEND": "", "GOKIN_MODEL": "", "GOKIN_ENGINE_MODE": "tools",
	} {
		env = replaceEnvironmentValue(env, key, value)
	}
	setenv = func(key, value string) { env = replaceEnvironmentValue(env, key, value) }
	run = func(args ...string) string {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, binary, args...)
		cmd.Dir, cmd.Env = work, env
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("gokin %v: %v\n%s\n%s", args, err, out, stderr.Bytes())
		}
		return string(out)
	}
	return work, cfgPath, setenv, run
}

func TestKimiCodeCLIWithToolContinuation(t *testing.T) {
	work, cfgPath, setenv, run := newModelTestCLI(t)
	if err := os.WriteFile(filepath.Join(work, "fixture.txt"), []byte("local-read-ok\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, []byte("# preserve my settings\napi: {active_provider: glm}\nmodel: {preset: glm, custom_base_url: 'https://previous.invalid/'}\nui: {theme: dark}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var models []catalogEntry
	if err := json.Unmarshal([]byte(run("models", "kimi", "--json")), &models); err != nil || len(models) != 7 {
		t.Fatalf("offline Kimi catalog: %+v (%v)", models, err)
	}
	if got := run("models", "use", "k3.1-pro", "--config", cfgPath, "--context-window", "262144"); !strings.Contains(got, "kimi / k3.1-pro") {
		t.Fatalf("save: %s", got)
	}
	before, err := os.ReadFile(cfgPath)
	if err != nil || bytes.Contains(before, []byte("previous.invalid")) || bytes.Contains(before, []byte("preset")) || !bytes.Contains(before, []byte("# preserve my settings")) {
		t.Fatalf("config update: %s (%v)", before, err)
	}

	setenv("GOKIN_API_KEY", "other-platform-key")
	diagnostic := run("doctor", "--config", cfgPath, "--bare")
	for _, want := range []string{"Backend: kimi", "Model: k3.1-pro", "Context window: 262144 tokens", "API key not configured", "GOKIN_KIMI_KEY"} {
		if !strings.Contains(diagnostic, want) || strings.Contains(diagnostic, "other-platform-key") {
			t.Fatalf("doctor missing %q or exposed a credential: %s", want, diagnostic)
		}
	}
	const key = "sk-kimi-local-fixture-for-cli"
	setenv("GOKIN_KIMI_KEY", key)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		round := requests.Add(1)
		if r.URL.Path != "/coding/v1/messages" || r.Method != "POST" || r.Header.Get("Authorization") != "Bearer "+key || r.UserAgent() != "gokin" {
			t.Errorf("incorrect Kimi endpoint, authorization or identity: %s %s %s", r.Method, r.URL.Path, r.UserAgent())
		}
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			Model    string          `json:"model"`
			Thinking map[string]any  `json:"thinking"`
			Output   map[string]any  `json:"output_config"`
			Messages json.RawMessage `json:"messages"`
		}
		if err := json.Unmarshal(raw, &req); err != nil || req.Model != "k3.1-pro" || len(req.Thinking) != 1 || req.Thinking["type"] != "enabled" || req.Output["effort"] != "high" || bytes.Contains(raw, []byte(`"cache_control":`)) || bytes.Contains(raw, []byte(key)) {
			t.Errorf("invalid Kimi payload on round %d: model=%q thinking=%v effort=%v err=%v", round, req.Model, req.Thinking, req.Output, err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		event := func(json string) { fmt.Fprintf(w, "data: %s\n\n", json) }
		event(`{"type":"message_start","message":{"role":"assistant","model":"k3.1-pro","usage":{"input_tokens":9,"cache_creation_input_tokens":3,"cache_read_input_tokens":5}}}`)
		switch round {
		case 1:
			event(`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`)
			event(`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"inspect fixture"}}`)
			event(`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"signed-replay"}}`)
			event(`{"type":"content_block_stop","index":0}`)
			event(`{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"call-1","name":"read","input":{"file_path":"fixture.txt"}}}`)
			event(`{"type":"content_block_stop","index":1}`)
			event(`{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":4}}`)
		case 2:
			for _, part := range []string{`"signature":"signed-replay"`, `"thinking":"inspect fixture"`, `"tool_use_id":"call-1"`, "local-read-ok"} {
				if !bytes.Contains(req.Messages, []byte(part)) {
					t.Errorf("missing continuation %q", part)
				}
			}
			event(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"CLI fixture completed."}}`)
			event(`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":6}}`)
		default:
			t.Errorf("unexpected Kimi request %d", round)
			event(`{"type":"error","error":{"type":"invalid_request_error","message":"unexpected extra call"}}`)
		}
		event(`{"type":"message_stop"}`)
	}))
	defer server.Close()
	out := run("--config", cfgPath, "--base-url", server.URL+"/coding", "--bare", "--no-self-review", "--tools", "read", "--permission-mode", "acceptEdits", "--max-turns", "3", "--timeout", "10s", "-p", "--output-format", "json", "--prompt", "Read fixture.txt and confirm.")
	var result app.HeadlessResult
	if err := json.Unmarshal([]byte(out), &result); err != nil || !strings.Contains(result.Result, "CLI fixture completed.") || requests.Load() != 2 || result.Cost.Tracked || strings.Contains(out, key) {
		t.Fatalf("CLI result %s, requests=%d err=%v", out, requests.Load(), err)
	}
	if u := result.Usage; u.InputTokens != 34 || u.CacheReadInputTokens != 10 || u.OutputTokens != 10 || u.TotalTokens != 44 {
		t.Errorf("usage totals include cache exactly once: %+v", u)
	}
	checkContext := func(want int, flags ...string) {
		t.Helper()
		args := []string{"--config", cfgPath, "--base-url", server.URL + "/coding", "--bare", "--no-session-persistence", "-p", "--output-format", "json", "--prompt", "/context"}
		var report app.HeadlessResult
		raw := run(append(args, flags...)...)
		if err := json.Unmarshal([]byte(raw), &report); err != nil || report.ContextUsage["raw_max_tokens"] != float64(want) || requests.Load() != 2 {
			t.Fatalf("context wanted %d: %v, %s", want, err, raw)
		}
	}
	checkContext(262144)
	checkContext(262144, "--provider", "kimi")
	checkContext(64000, "--context-window", "64000")
	checkContext(1048576, "--model", "k3.2-flash")
	setenv("GOKIN_KIMI_KEY", "")
	var saved chat.SessionUsageReport
	if err := json.Unmarshal([]byte(run("sessions", "usage", result.SessionID)), &saved); err != nil || saved.CostTracked || !saved.Recorded || saved.TotalTokens != 44 || saved.CacheCreationInputTokens != 6 || saved.CacheReadInputTokens != 10 || saved.Models["k3.1-pro"].Provider != "kimi" || saved.Models["k3.1-pro"].ContextWindow != 262144 {
		t.Errorf("offline Kimi usage = %+v, %v", saved, err)
	}
	if after, err := os.ReadFile(cfgPath); err != nil || !bytes.Equal(before, after) {
		t.Fatal("run persisted overrides or credentials")
	}
	run("models", "use", "k3.1-pro", "--config", cfgPath, "--context-window", "0")
	setenv("GOKIN_KIMI_KEY", key)
	checkContext(1048576)
}

func TestOllamaInstalledCLI(t *testing.T) {
	_, path, setenv, run := newModelTestCLI(t)
	setenv("GOKIN_KIMI_KEY", "private-kimi-test-credential")
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != "GET" || r.URL.Path != "/api/tags" || r.Header.Get("Authorization") != "" || r.Header.Get("x-api-key") != "" {
			t.Error("Ollama discovery used the wrong endpoint or forwarded a hosted key")
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, "{\"models\":[{\"name\":\"qwen3:8b\"},{\"name\":\"kimi-k2:latest\"},{\"name\":\"qwen3:8b\"}]}")
	}))
	defer srv.Close()
	settings := fmt.Sprintf("api: {active_provider: kimi, ollama_base_url: %q}\nmodel: {provider: kimi, name: k3.1-pro, custom_base_url: 'https://other.invalid', fallback_providers: [glm]}\n", srv.URL)
	if err := os.WriteFile(path, []byte(settings), 0600); err != nil {
		t.Fatal(err)
	}
	run("models", "ollama", "--config", path)
	if calls.Load() != 0 {
		t.Fatal("offline catalog contacted Ollama")
	}
	var entries []catalogEntry
	out := run("models", "ollama", "--installed", "--config", path, "--json")
	if err := json.Unmarshal([]byte(out), &entries); err != nil || len(entries) != 2 || entries[0].ID != "kimi-k2:latest" || entries[0].Provider != "ollama" || entries[1].ID != "qwen3:8b" || calls.Load() != 1 {
		t.Fatalf("unexpected installed models %s, err %v, requests %d", out, err, calls.Load())
	}
	run("models", "use", "--provider", "ollama", entries[0].ID, "--config", path)
	check := run("doctor", "--config", path, "--bare")
	if !strings.Contains(check, "Backend: ollama") || !strings.Contains(check, "Model: kimi-k2:latest") || calls.Load() != 1 {
		t.Fatalf("local tag switched provider or made a model request: %s", check)
	}
}
