package client

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ollama/ollama/api"
	"google.golang.org/genai"
)

func TestOllamaStreamPairsToolsAcrossChunksAndRounds(t *testing.T) {
	t.Setenv("GOKIN_PROVIDER_HEALTH_FILE", t.TempDir()+"/health.json")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req api.ChatRequest
		if r.URL.Path != "/api/chat" || json.NewDecoder(r.Body).Decode(&req) != nil {
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		msg := req.Messages
		if len(req.Tools) != 1 || len(msg) < 2 || msg[0].Role != "system" || msg[0].Content != "Rules." ||
			!strings.Contains(msg[1].Content, "Current task.") {
			t.Errorf("missing tool schema, instructions or input: %d tools, %+v", len(req.Tools), msg)
		}
		w.Header().Set("Content-Type", "application/x-ndjson")
		switch requests.Add(1) {
		case 1:
			for _, path := range []string{"a", "b"} {
				fmt.Fprintf(w, `{"message":{"role":"assistant",`+
					`"tool_calls":[{"function":{"index":0,"name":"read","arguments":{"path":%q}}}]},"done":false}`+"\n", path)
			}
			fmt.Fprintln(w, `{"message":{"role":"assistant"},"done":true}`)
		case 2, 3:
			if len(msg) < 5 || len(msg[2].ToolCalls) != 2 {
				t.Errorf("lost assistant tool batch: %+v", msg)
			} else {
				for i, call := range msg[2].ToolCalls {
					result := msg[3+i]
					if result.Role != "tool" || result.ToolCallID == "" || result.ToolCallID != call.ID ||
						result.ToolName != "read" || !strings.Contains(result.Content, fmt.Sprintf("file-%d", i)) {
						t.Errorf("mismatched tool results: %+v", msg)
					}
				}
			}
			if requests.Load() == 2 {
				fmt.Fprintln(w, `{"message":{"role":"assistant",`+
					`"tool_calls":[{"function":{"name":"read","arguments":{"path":"c"}}}]},"done":true}`)
			} else {
				if len(msg) != 7 || msg[6].Role != "tool" || msg[6].Content != "file-2" {
					t.Errorf("missing latest result: %+v", msg)
				}
				fmt.Fprintln(w, `{"message":{"role":"assistant","content":"Done."},"done":true,"prompt_eval_count":24,`+
					`"eval_count":2}`)
			}
		default:
			t.Errorf("unexpected extra round")
		}
	}))
	defer server.Close()
	c, err := NewOllamaClient(OllamaConfig{Model: "qwen3-coder:30b", BaseURL: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.setDirectHealthTracking(false)
	c.SetSystemInstruction("Rules.")
	c.SetTurnContext("Current task.")
	c.SetTools([]*genai.Tool{{FunctionDeclarations: []*genai.FunctionDeclaration{{Name: "read"}}}})
	history := []*genai.Content{genai.NewContentFromText("Compare.", genai.RoleUser)}
	var results []*genai.FunctionResponse
	ids := make(map[string]bool)
	for round, want := range []int{2, 1, 0} {
		var stream *StreamingResponse
		if round == 0 {
			stream, err = c.SendMessage(ctx, "Compare.")
		} else {
			stream, err = c.SendFunctionResponse(ctx, history, results)
		}
		if err != nil {
			t.Fatal(err)
		}
		response, err := stream.CollectContext(ctx)
		if err != nil || len(response.FunctionCalls) != want {
			t.Fatalf("round %d: %+v, %v", round, response, err)
		}
		if want == 0 {
			if response.Text != "Done." || response.InputTokens != 24 || response.OutputTokens != 2 {
				t.Errorf("incorrect final response: %+v", response)
			}
			break
		}
		if len(results) > 0 {
			replies := &genai.Content{Role: genai.RoleUser}
			for _, r := range results {
				replies.Parts = append(replies.Parts, &genai.Part{FunctionResponse: r})
			}
			history = append(history, replies)
		}
		history = append(history, &genai.Content{Role: genai.RoleModel, Parts: ResponsePartsForHistory(response)})
		results = nil
		for _, call := range response.FunctionCalls {
			if call.ID == "" || ids[call.ID] {
				t.Fatalf("empty or reused ID %q in round %d", call.ID, round)
			}
			results = append(results, &genai.FunctionResponse{
				ID: call.ID, Name: call.Name,
				Response: map[string]any{"content": fmt.Sprintf("file-%d", len(ids))},
			})
			ids[call.ID] = true
		}
	}
}

func TestOllamaRejectsRedirectToDifferentServer(t *testing.T) {
	var hits atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		fmt.Fprint(w, `{"models":[]}`)
	}))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/api/tags", http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	c, err := NewOllamaClient(OllamaConfig{Model: "local", BaseURL: srv.URL, APIKey: "fixture-key"})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.ListModels(t.Context()); err == nil || hits.Load() != 0 {
		t.Fatalf("catalog left configured host: %v, hits %d", err, hits.Load())
	}
}
