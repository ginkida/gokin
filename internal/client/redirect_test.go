package client

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestHostedClientKeepsKeyAndPromptOnConfiguredServer(t *testing.T) {
	for _, status := range []int{http.StatusFound, http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		var leaked atomic.Int32
		other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			leaked.Add(1)
			body, _ := io.ReadAll(r.Body)
			t.Errorf("status %d: request reached another server: key=%q body=%d bytes", status, r.Header.Get("x-api-key"), len(body))
		}))
		var requests atomic.Int32
		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			http.Redirect(w, r, other.URL+"/v1/messages", status)
		}))
		c, err := NewAnthropicClient(AnthropicConfig{APIKey: "fixture-key-not-real", BaseURL: origin.URL, Model: "glm-5.3-flash", Provider: "glm", StreamEnabled: true})
		if err != nil {
			t.Fatal(err)
		}
		stream, err := c.SendMessage(t.Context(), "private prompt")
		if err == nil {
			_, err = stream.Collect()
		}
		if err == nil || !IsTerminalProviderError(err) || IsRetryableError(err) || !strings.Contains(err.Error(), "refused") {
			t.Fatalf("status %d: error = %v, want a terminal redirect refusal", status, err)
		}
		if requests.Load() != 1 || leaked.Load() != 0 {
			t.Fatalf("status %d: origin requests=%d leaked=%d", status, requests.Load(), leaked.Load())
		}
		origin.Close()
		other.Close()
	}
}

func TestSameServerRedirects(t *testing.T) {
	for _, tc := range []struct {
		base, target string
		ok           bool
	}{
		{"https://gateway.test/v1", "https://gateway.test/v2", true},
		{"http://gateway.test", "https://gateway.test/v1", true},
		{"https://gateway.test", "http://gateway.test/v1", false},
		{"https://gateway.test", "https://gateway.test:8443/v1", false},
		{"https://gateway.test", "https://gateway.test.evil.test/v1", false},
	} {
		base, _ := http.NewRequest(http.MethodPost, tc.base, nil)
		target, _ := http.NewRequest(http.MethodPost, tc.target, nil)
		if err := sameServerRedirects(base.URL)(target, []*http.Request{base}); (err == nil) != tc.ok {
			t.Errorf("%s -> %s: err=%v, want ok=%v", tc.base, tc.target, err, tc.ok)
		}
	}
}
