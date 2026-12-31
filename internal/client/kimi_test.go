package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"gokin/internal/config"
)

func testKimiConfig(t *testing.T) *config.Config {
	t.Helper()
	for _, name := range config.GetProvider("kimi").EnvVars {
		t.Setenv(name, "")
	}
	t.Setenv("GOKIN_PROVIDER_HEALTH_FILE", t.TempDir()+"/health.json")
	cfg := config.DefaultConfig()
	cfg.Model.Name = "k3.1-pro"
	cfg.API.KimiKey = "sk-kimi-test-fixture-only"
	return cfg
}

func TestKimiFactoryUsesSubscriptionAndIsolatedCredentials(t *testing.T) {
	cfg := testKimiConfig(t)
	defer ClosePool()
	cfg.API.APIKey, cfg.API.GLMKey = "legacy-key-must-not-leak", "glm-key-must-not-leak"
	cfg.API.KimiKey = ""
	t.Setenv("MOONSHOT_API_KEY", "developer-platform-is-separate")
	if _, err := NewClient(t.Context(), cfg, ""); err == nil || !strings.Contains(err.Error(), "GOKIN_KIMI_KEY") {
		t.Fatalf("missing subscription key: %v", err)
	}
	t.Setenv("KIMI_API_KEY", "sk-kimi-test-first")
	cfg.API.Retry.Providers = map[string]config.ProviderRetryConfig{"KiMi": {StreamIdleTimeout: 72 * time.Second}}
	first, err := NewClient(t.Context(), cfg, "")
	if err != nil {
		t.Fatal(err)
	}
	c := first.(*AnthropicClient)
	if c.GetProvider() != "kimi" || c.config.BaseURL != "https://api.kimi.ai/coding" || c.GetModel() != "k3.1-pro" ||
		c.config.APIKey != "sk-kimi-test-first" || c.config.StreamIdleTimeout != 72*time.Second || c.config.MaxRetries != 0 ||
		c.supportsPromptCaching() || !c.requiresThinkingReplay() {
		t.Fatal("unexpected Kimi transport, cache, key, timeouts, or replay policy")
	}
	t.Setenv("GOKIN_KIMI_KEY", "sk-kimi-test-rotated")
	next, err := NewClient(t.Context(), cfg, "")
	if err != nil || next.(*AnthropicClient).config.APIKey != "sk-kimi-test-rotated" || c.config.APIKey != "sk-kimi-test-first" {
		t.Fatalf("pooled client retained wrong credential after rotation: %v", err)
	}
	if _, err := NewClient(t.Context(), cfg, "k3.1-pr0"); err == nil || !strings.Contains(err.Error(), "gokin models kimi") {
		t.Fatalf("typo could silently route to another model: %v", err)
	}
	cfg.Model.FallbackProviders = []string{"ollama"}
	if _, err := NewClient(t.Context(), cfg, "k3.1-pr0"); err == nil || !strings.Contains(err.Error(), "gokin models kimi") {
		t.Fatalf("fallback concealed an invalid primary ID: %v", err)
	}
	cfg.Model.FallbackProviders = nil
	cancelled, cancel := context.WithCancel(t.Context())
	cancel() // A regression must not reach a real provider.
	if _, err := c.WithModel("k3.1-pr0").SendMessage(cancelled, "test"); err == nil || !strings.Contains(err.Error(), "gokin models kimi") {
		t.Fatalf("auxiliary model bypassed the catalog: %v", err)
	}
	cfg.Model.CustomBaseURL = "https://gateway.example.invalid/anthropic"
	if _, err := NewClient(t.Context(), cfg, "custom-deployment"); err != nil {
		t.Fatalf("custom deployment rejected: %v", err)
	}
}

func TestKimiCatalogReasoningAndEffort(t *testing.T) {
	cfg := testKimiConfig(t)
	for _, tc := range []struct {
		model, mode, effort, wantMode, wantEffort string
	}{
		{"k3.1-pro", "auto", "", "enabled", "high"},
		{"k3.1-pro", "auto", "auto", "enabled", "high"},
		{"k3.1-pro-highspeed", "off", "auto", "enabled", "low"},
		{"k3.2-flash", "off", "max", "enabled", "max"},
		{"k3", "off", "", "enabled", "low"},
		{"k3-256k", "on", "low", "enabled", "low"},
		{"kimi-for-coding", "on", "high", "enabled", "high"},
		{"kimi-for-coding", "off", "", "disabled", ""},
		{"kimi-for-coding-highspeed", "on", "max", "enabled", ""},
	} {
		t.Run(tc.model+"/"+tc.mode, func(t *testing.T) {
			cfg.Model.ThinkingMode, cfg.Model.ReasoningEffort = tc.mode, tc.effort
			raw, err := newKimiClient(cfg, tc.model)
			if err != nil {
				t.Fatal(err)
			}
			c := raw.(*AnthropicClient)
			defer c.Close()
			body := map[string]any{}
			c.applyReasoningSettings(t.Context(), body, tc.model, c.config.EnableThinking, c.config.ThinkingBudget, c.config.ReasoningEffort, 8192, .4)
			thinking, _ := body["thinking"].(map[string]any)
			output, _ := body["output_config"].(map[string]any)
			if len(thinking) != 1 || thinking["type"] != tc.wantMode || body["temperature"] != nil || (tc.wantEffort == "") != (output == nil) || (output != nil && output["effort"] != tc.wantEffort) {
				t.Fatalf("incorrect Kimi request: %#v", body)
			}
			if config.KimiK3(tc.model) {
				c.SetThinkingBudget(0)
				if !c.requiresThinkingReplay() || !c.config.EnableThinking {
					t.Fatal("adaptive zero disabled mandatory thinking")
				}
				want := tc.wantEffort
				if tc.effort == "auto" {
					want = "low"
				}
				if got := c.EffectiveReasoningEffort(t.Context()); got != want {
					t.Fatalf("effort after zero budget = %q, want %q", got, want)
				}
			}
		})
	}
}

func TestKimiHTTPAndStreamErrors(t *testing.T) {
	for _, tc := range []struct {
		status             int
		typ, message, code string
	}{
		{401, "authentication_error", "Invalid Authentication", "kimi_authentication_failed"},
		{403, "permission_error", "Your current plan supports only k3.1-pro up to 256K context", "kimi_context_access_denied"},
		{403, "permission_error", "Your current subscription does not have access to k3.1-pro-highspeed", "kimi_highspeed_access_denied"},
		{403, "permission_error", "Your current subscription does not have access to k3.1-pro", "kimi_access_denied"},
		{404, "not_found_error", "method not found", "kimi_model_not_found"},
		{400, "invalid_request_error", "Your model id does not exist", "kimi_model_not_found"},
		{400, "invalid_request_error", "thinking is enabled but reasoning_content is missing", "kimi_reasoning_replay_missing"},
		{400, "invalid_request_error", "Blocked by model safety policy", "kimi_invalid_request"},
		{429, "rate_limit_error", "You've reached your 5-hour usage limit", "kimi_quota_exhausted"},
		{429, "rate_limit_error", "You've reached your weekly (7-day) usage limit", "kimi_quota_exhausted"},
		{429, "rate_limit_error", "You've reached your monthly usage limit for this billing cycle", "kimi_quota_exhausted"},
		{429, "rate_limit_error", "Your credit balance is insufficient", "kimi_insufficient_balance"},
		{429, "rate_limit_error", "Your organization's Extra Usage balance has run out", "kimi_insufficient_balance"},
		{429, "rate_limit_error", "You've reached the Extra Usage limit set for your account", "kimi_insufficient_balance"},
		{400, "invalid_request_error", "Your request exceeded model token limit: 262144", "context"},
		{400, "invalid_request_error", "total message size 3000000 exceeds limit 2097152", "context"},
		{429, "rate_limit_error", "You've reached your concurrent request limit", "retry"},
		{429, "rate_limit_error", "We're receiving too many requests", "retry"},
		{503, "overloaded_error", "The engine is currently overloaded", "retry"},
	} {
		for _, sse := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/%d/sse=%t", tc.code, tc.status, sse), func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					raw, _ := json.Marshal(map[string]any{"type": "error", "error": map[string]string{"type": tc.typ, "message": tc.message}})
					if sse {
						w.Header().Set("Content-Type", "text/event-stream")
						fmt.Fprintf(w, "data: %s\n\n", raw)
					} else {
						w.Header().Set("Retry-After", "12")
						w.WriteHeader(tc.status)
						_, _ = w.Write(raw)
					}
				}))
				defer srv.Close()
				c := &AnthropicClient{config: AnthropicConfig{APIKey: "fixture", BaseURL: srv.URL, Provider: "kimi", Model: "k3.1-pro", StreamIdleTimeout: time.Second, MaxTokens: 4096}, httpClient: srv.Client()}
				stream, err := c.SendMessage(t.Context(), "hello")
				if err == nil {
					_, err = stream.Collect()
				}
				if err == nil {
					t.Fatal("expected Kimi error")
				}
				switch tc.code {
				case "context":
					if !IsContextTooLongError(err) || IsTerminalProviderError(err) {
						t.Fatalf("must compact: %v", err)
					}
				case "retry":
					var httpErr *HTTPError
					if !IsRetryableError(err) || !IsOverloadError(err) || !errors.As(err, &httpErr) || !sse && httpErr.RetryAfter != 12*time.Second {
						t.Fatalf("transient overload lost retry policy: %v", err)
					}
				default:
					var terminal *TerminalProviderError
					if !errors.As(err, &terminal) || terminal.Code != tc.code || IsRetryableError(err) || IsOverloadError(err) {
						t.Fatalf("expected terminal %s, got %v", tc.code, err)
					}
					if (tc.code == "kimi_invalid_request" || tc.code == "kimi_reasoning_replay_missing") && shouldFallbackToNextProvider(err) {
						t.Fatalf("should not forward rejected payload: %v", err)
					}
				}
			})
		}
	}
}
