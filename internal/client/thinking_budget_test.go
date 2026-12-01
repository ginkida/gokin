package client

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"google.golang.org/genai"
)

func TestOllamaRequestThinkingBudget(t *testing.T) {
	bodies := make(chan json.RawMessage, 3)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		bodies <- body["think"]
		w.Header().Set("Content-Type", "application/x-ndjson")
		_, _ = fmt.Fprintln(w, `{"message":{"role":"assistant","content":"fixture"},"done":true}`)
	}))
	defer server.Close()
	c, err := NewOllamaClient(OllamaConfig{Model: "qwen3", BaseURL: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	ctx := t.Context()
	for _, tc := range []struct {
		name string
		want string
		send func() (*StreamingResponse, error)
	}{
		{"enabled", "true", func() (*StreamingResponse, error) {
			return c.SendMessage(ContextWithThinkingBudget(ctx, 4096), "prompt")
		}},
		{"disabled continuation", "false", func() (*StreamingResponse, error) {
			return c.SendFunctionResponse(ContextWithThinkingBudget(ctx, 0), []*genai.Content{
				{Role: genai.RoleUser, Parts: []*genai.Part{{Text: "prompt"}}},
			}, []*genai.FunctionResponse{{Name: "read", Response: map[string]any{"content": "fixture"}}})
		}},
		{"default", "", func() (*StreamingResponse, error) {
			return c.SendMessage(ctx, "prompt")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stream, err := tc.send()
			if err != nil {
				t.Fatal(err)
			}
			for chunk := range stream.Chunks {
				if chunk.Error != nil {
					t.Fatal(chunk.Error)
				}
			}
			if got := string(<-bodies); got != tc.want {
				t.Fatalf("think = %q, want %q", got, tc.want)
			}
		})
	}
}
