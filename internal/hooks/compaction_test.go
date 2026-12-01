package hooks

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestCompactionHookSchemaAndPayload(t *testing.T) {
	for _, event := range []string{"PreCompact", "PostCompact"} {
		for _, handler := range []string{"command", "http", "mcp_tool"} {
			fields := "command: echo"
			if handler == "http" {
				fields = "url: https://example.invalid/hook"
			}
			if handler == "mcp_tool" {
				fields = "server: check, tool: observe"
			}
			definitions, err := parseClaudeTest(t, event+": [{matcher: 'manual|auto', hooks: [{type: "+handler+", "+fields+"}]}]")
			if err != nil || len(definitions) != 1 || definitions[0].Timeout != 600*time.Second {
				t.Fatalf("%s %s: %#v %v", event, handler, definitions, err)
			}
		}
		for _, handler := range []string{"prompt", "agent"} {
			if _, err := parseClaudeTest(t, event+": [{hooks: [{type: "+handler+", prompt: check}]}]"); err == nil {
				t.Fatalf("%s accepted %s", event, handler)
			}
		}
		for _, custom := range []*string{nil, ptrCompactText("retain literal $HOME and $(whoami)")} {
			hook := &Hook{Type: claudeEventTypes[event], Claude: &ClaudeCommand{Event: event}}
			hctx := NewContext("manual", nil, "/workspace")
			hctx.Trigger, hctx.CustomInstructions, hctx.CompactSummary = "manual", custom, "generated summary"
			data, _, err := claudeInput(ContextWithRuntimeInfo(t.Context(), RuntimeInfo{SessionID: "session"}), hook, hctx)
			var input map[string]any
			if err != nil || json.Unmarshal(data, &input) != nil || input["trigger"] != "manual" || input["session_id"] != "session" || input["tool_name"] != nil {
				t.Fatalf("payload %s %v", data, err)
			}
			if event == "PreCompact" {
				value, present := input["custom_instructions"]
				if !present || custom == nil && value != nil || custom != nil && value != *custom || input["compact_summary"] != nil {
					t.Fatalf("lost instructions/null: %s", data)
				}
			} else if input["compact_summary"] != "generated summary" || input["custom_instructions"] != nil {
				t.Fatalf("lost summary: %s", data)
			}
		}
	}
}
func ptrCompactText(value string) *string { return &value }

func TestCompactionHookDecisionsAndGuidance(t *testing.T) {
	for _, test := range []struct {
		stdout, stderr  string
		exit            int
		block, guidance string
	}{
		{stdout: "retain migration decisions", guidance: "retain migration decisions"},
		{stdout: `{"decision":"block","reason":"policy"}`, block: "policy"},
		{stderr: "do not compact", exit: 2, block: "do not compact"},
		{stdout: `{invalid`, stderr: "preserve context", exit: 2, block: "preserve context"},
		{stdout: "failed instructions", stderr: "failed", exit: 1},
	} {
		hook := &Hook{Type: PreCompact, Claude: &ClaudeCommand{Event: "PreCompact"}}
		result := interpretClaudeResult(Result{Hook: hook}, test.stdout, test.stderr, test.exit)
		if result.BlockReason != test.block || result.CompactionInstructions != test.guidance {
			t.Fatalf("result: %#v", result)
		}
	}
	for _, event := range []Type{PreCompact, PostCompact} {
		name := "PreCompact"
		if event == PostCompact {
			name = "PostCompact"
		}
		hook := &Hook{Type: event, Claude: &ClaudeCommand{Event: name}}
		output := `{"continue":false,"systemMessage":"discard","hookSpecificOutput":{"additionalContext":"do not inject"}}`
		result := interpretClaudeResult(Result{Hook: hook}, output, "", 0)
		if result.StopReason != "" || result.SystemMessage != "" || result.AdditionalContext != "" {
			t.Fatalf("leaked controls: %#v", result)
		}
		if event == PostCompact && result.CompactionInstructions != "" {
			t.Fatal("post hook modified summary")
		}
	}
	hook := &Hook{Type: PostCompact, Claude: &ClaudeCommand{Event: "PostCompact"}}
	for _, exit := range []int{0, 2} {
		result := interpretClaudeResult(Result{Hook: hook}, `{"decision":"block","continue":false}`, "cannot stop compaction", exit)
		if result.BlockReason != "" || result.StopReason != "" || result.Output != "" {
			t.Fatalf("post hook acquired decision control: %#v", result)
		}
	}
}

func TestCompactionHookUnicodeInstructionCap(t *testing.T) {
	text := strings.Repeat("界", 10001)
	hook := &Hook{Type: PreCompact, Claude: &ClaudeCommand{Event: "PreCompact"}}
	result := interpretClaudeResult(Result{Hook: hook}, text, "", 0)
	want := strings.Repeat("界", 10000) + "\n[PreCompact output truncated]"
	if result.CompactionInstructions != want {
		t.Fatalf("unicode instruction cap: %d", len(result.CompactionInstructions))
	}
}

func TestCompactionHooksExecuteMatchingCommandsAndFailures(t *testing.T) {
	for _, failure := range []string{"continue", "block"} {
		t.Run(failure, func(t *testing.T) {
			root, user := t.TempDir(), t.TempDir()
			manager := NewManager(true, root)
			manager.ConfigureClaudeSettings(root, user, true)
			writeClaudeSettingsTestFile(t, user+"/settings.json", map[string]any{"hooks": map[string]any{"PreCompact": []any{
				map[string]any{"matcher": "manual", "hooks": []any{map[string]any{"type": "command", "command": "printf 'hook failed' >&2; exit 1", "onFailure": failure}}},
				map[string]any{"matcher": "auto", "hooks": []any{map[string]any{"type": "command", "command": "printf auto-guidance"}}},
			}}})
			results := manager.RunPreCompact(t.Context(), root, "manual", nil)
			if len(results) != 1 || results[0].Error == nil || (results[0].BlockReason != "") != (failure == "block") {
				t.Fatalf("onFailure=%s: %#v", failure, results)
			}
			results = manager.RunPreCompact(t.Context(), root, "auto", nil)
			if len(results) != 1 || results[0].CompactionInstructions != "auto-guidance" {
				t.Fatalf("auto matcher: %#v", results)
			}
		})
	}
}

func TestCompactionAsyncHooksDiscardOrdinaryOutput(t *testing.T) {
	for _, event := range []string{"PreCompact", "PostCompact"} {
		t.Run(event, func(t *testing.T) {
			root := t.TempDir()
			m := NewManager(true, root)
			owner := NewAsyncScope(t.Context(), nil)
			defer owner.Close()
			scope := &Scope{}
			registration, err := scope.Prepare("compact", []ClaudeCommand{{Event: event, Async: true, Timeout: time.Second, Command: `printf '%s' '{"continue":false,"decision":"block","systemMessage":"IGNORE_ASYNC_COMPACT","hookSpecificOutput":{"additionalContext":"IGNORE_ASYNC_CONTEXT"}}'`}})
			if err != nil {
				t.Fatal(err)
			}
			registration.Commit()
			ctx := ContextWithAsyncScope(ContextWithScope(t.Context(), scope), owner)
			var results []Result
			if event == "PreCompact" {
				results = m.RunPreCompact(ctx, root, "manual", nil)
			} else {
				results = m.RunPostCompact(ctx, root, "manual", "committed summary")
			}
			if len(results) != 1 || results[0].Error != nil || results[0].asyncJob == nil || results[0].BlockReason != "" || results[0].CompactionInstructions != "" {
				t.Fatalf("async hook blocked or supplied late instructions: %+v", results)
			}
			owner.wg.Wait()
			if notes := TakeAsyncNotes(ctx); notes != "" || owner.HasRewake() {
				t.Fatalf("ordinary compaction output leaked: %q", notes)
			}
		})
	}
}

func TestCompactionHTTPAndMCPHookPayloadAndDecision(t *testing.T) {
	for _, handler := range []string{"http", "mcp_tool"} {
		for _, event := range []string{"PreCompact", "PostCompact"} {
			t.Run(handler+"/"+event, func(t *testing.T) {
				root := t.TempDir()
				m := NewManager(true, root)
				scope := &Scope{}
				definition := ClaudeCommand{Event: event, Handler: handler, Timeout: time.Second}
				inputs := make(chan map[string]any, 1)
				response := `{"decision":"block","reason":"preserve original","continue":false,"systemMessage":"ignored"}`
				if handler == "http" {
					server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						var input map[string]any
						if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
							t.Error(err)
						}
						inputs <- input
						fmt.Fprint(w, response)
					}))
					defer server.Close()
					definition.URL = server.URL
				} else {
					definition.MCPServer = "fixture"
					definition.MCPTool = "check"
					definition.MCPInput = map[string]any{"trigger": "${trigger}", "session_id": "${session_id}", "hook_event_name": "${hook_event_name}"}
					if event == "PostCompact" {
						definition.MCPInput["compact_summary"] = "${compact_summary}"
					}
					m.SetMCPHookInvoker(func(ctx context.Context, server, tool string, args map[string]any) (MCPHookOutput, error) {
						inputs <- args
						return MCPHookOutput{Text: response}, nil
					})
				}
				registration, err := scope.Prepare("compact", []ClaudeCommand{definition})
				if err != nil {
					t.Fatal(err)
				}
				registration.Commit()
				ctx := ContextWithRuntimeInfo(ContextWithScope(t.Context(), scope), RuntimeInfo{SessionID: "captured-session"})
				var results []Result
				if event == "PreCompact" {
					results = m.RunPreCompact(ctx, root, "manual", ptrCompactText("retain API"))
				} else {
					results = m.RunPostCompact(ctx, root, "auto", "committed summary")
				}
				if len(results) != 1 || results[0].Error != nil || (results[0].BlockReason != "") != (event == "PreCompact") || results[0].StopReason != "" || results[0].SystemMessage != "" {
					t.Fatalf("wrong control: %+v", results)
				}
				input := <-inputs
				wantTrigger := "manual"
				if event == "PostCompact" {
					wantTrigger = "auto"
				}
				if input["session_id"] != "captured-session" || input["hook_event_name"] != event || input["trigger"] != wantTrigger {
					t.Fatalf("wrong %s input: %#v", handler, input)
				}
				if event == "PostCompact" && input["compact_summary"] != "committed summary" {
					t.Fatalf("missing summary: %#v", input)
				}
			})
		}
	}
}
