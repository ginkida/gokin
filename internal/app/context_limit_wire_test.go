package app

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"gokin/internal/client"
	"gokin/internal/config"
	appcontext "gokin/internal/context"
	"gokin/internal/testkit"
	"gokin/internal/tools"
)

// The provider must keep seeing the opening request of a fresh session, before
// and after context recovery, even when its text resembles instructions.
func TestOpeningRequestReachesProviderAcrossContextRecovery(t *testing.T) {
	prompt := "IMPORTANT: update value.py using this specification. " + strings.Repeat("Each record keeps its own checksum. ", 60) + "END_OF_SPEC"
	const toolRounds = 4
	var bodies []string // written by the handler, read after the run
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body struct {
			Messages json.RawMessage `json:"messages"`
		}
		_ = json.Unmarshal(raw, &body)
		bodies = append(bodies, string(body.Messages))
		n := len(bodies)
		if n == toolRounds+1 {
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `{"error":{"type":"invalid_request_error","message":"prompt is too long"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if n <= toolRounds {
			fmt.Fprintf(w, "data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"read-%d\",\"name\":\"read\",\"input\":{}}}\n\n", n)
			fmt.Fprintf(w, "data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"file_path\\\":\\\"part-%d\\\"}\"}}\n\n", n)
			fmt.Fprint(w, "data: {\"type\":\"content_block_stop\",\"index\":0}\n\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"}}\n\n")
		} else {
			text := "Complete."
			if n == toolRounds+2 {
				text = "Summary of earlier work: parts 1 to 3 of the records were read."
			}
			fmt.Fprintf(w, "data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":%q}}\n\n", text)
			fmt.Fprint(w, "data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"}}\n\n")
		}
		fmt.Fprint(w, "data: {\"type\":\"message_stop\"}\n\n")
	}))
	defer server.Close()
	c, err := client.NewAnthropicClient(client.AnthropicConfig{Model: "glm-5", Provider: "glm", APIKey: "test", BaseURL: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	c.SetSystemInstruction("You are a coding assistant.")
	read := &appHeadlessScriptedTool{name: "read"}
	for range toolRounds {
		read.results = append(read.results, tools.NewSuccessResult(strings.Repeat("record contents ", 200)))
	}
	a, executor := newHeadlessPolicyTestApp(t, testkit.NewMockClient(), read)
	a.config.Model.Provider, a.config.Model.Name = "glm", "glm-5"
	a.client = c
	executor.SetClient(c)
	a.contextManager = appcontext.NewContextManager(t.Context(), a.session, c,
		&config.ContextConfig{EnableAutoSummary: true, MaxInputTokens: 100000})
	defer a.contextManager.Close()
	a.contextManager.SetSummaryStrategy(appcontext.SummaryStrategy{
		InitialMessageCount: 1, RecentMessageCount: 2, MinMessagesForSummary: 1, MaxHistorySize: 1000,
	})
	result, err := a.RunHeadlessWithOptions(t.Context(), prompt, HeadlessOptions{
		Stdout: io.Discard, Stderr: io.Discard, NoSelfReview: true,
	})
	if err != nil || result.Result != "Complete." || len(bodies) != toolRounds+3 {
		t.Fatalf("requests=%d result=%q err=%v", len(bodies), result.Result, err)
	}
	for i, body := range bodies {
		if i == toolRounds+1 {
			continue // the summary of the middle of the conversation
		}
		if got := strings.Count(body, "END_OF_SPEC"); got != 1 {
			t.Errorf("request %d carries the full requirements %d times, want once", i+1, got)
		}
	}
	if !strings.Contains(bodies[len(bodies)-1], "without repeating") {
		t.Error("the last request is not the recovery retry")
	}
}
