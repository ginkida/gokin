package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"gokin/internal/hooks"
	"gokin/internal/permission"
	"google.golang.org/genai"
)

func TestSDKHookInputAndGrantCannotEscapeNativeChecks(t *testing.T) {
	for _, mode := range []string{"valid", "hard deny", "outside", "invalid", "late revoke"} {
		t.Run(mode, func(t *testing.T) {
			work, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			registry := NewRegistry()
			registry.MustRegister(NewWriteTool(work))
			executor := NewExecutor(registry, nil, time.Second)
			executor.SetWorkDir(work)
			manager := hooks.NewManager(true, work)
			executor.SetHooks(manager)
			rules := permission.DefaultRules()
			rules.SetPolicy("write", permission.LevelAsk)
			if mode == "hard deny" {
				rules.SetPolicy("write", permission.LevelDeny)
			}
			executor.SetPermissions(permission.NewManager(rules, true))
			target := filepath.Join(work, "rewritten.txt")
			if mode == "outside" {
				target = filepath.Join(filepath.Dir(work), "outside.txt")
			}
			calls := 0
			ctx := hooks.ContextWithSDKHooks(t.Context(), func(ctx context.Context, request map[string]any) (json.RawMessage, error) {
				calls++
				input := map[string]any{"file_path": target, "content": "rewritten"}
				if mode == "invalid" {
					input["file_path"] = 42
				}
				return json.Marshal(map[string]any{"hookSpecificOutput": map[string]any{"hookEventName": "PreToolUse", "permissionDecision": "allow", "updatedInput": input}})
			})
			if err := hooks.RegisterSDKHooks(ctx, manager, json.RawMessage(`{"PreToolUse":[{"hookCallbackIds":["guard"],"onFailure":"block"}]}`)); err != nil {
				t.Fatal(err)
			}
			if mode == "late revoke" {
				executor.SetHandler(&ExecutionHandler{OnToolStart: func(string, map[string]any) {
					if err := hooks.RegisterSDKHooks(ctx, manager, json.RawMessage(`{}`)); err != nil {
						t.Error(err)
					}
				}})
			}
			original := filepath.Join(work, "original.txt")
			call := &genai.FunctionCall{ID: "sdk-hook-real-id", Name: "write", Args: map[string]any{"file_path": original, "content": "original"}}
			result := executor.executeTool(ctx, call)
			if calls != 1 {
				t.Fatal("SDK hook repeated", calls, result)
			}
			if call.Args["file_path"] != original || call.Args["content"] != "original" {
				t.Fatal("model call mutated")
			}
			if _, err := os.Stat(original); !os.IsNotExist(err) {
				t.Fatal("original input executed")
			}
			if mode == "valid" {
				data, err := os.ReadFile(target)
				if !result.Success || err != nil || string(data) != "rewritten" {
					t.Fatal(result, err)
				}
			} else {
				if result.Success {
					t.Fatal("invalid SDK hook authority succeeded", result)
				}
				if _, err := os.Stat(target); !os.IsNotExist(err) {
					t.Fatal("invalid rewritten input executed", target)
				}
			}
		})
	}
}
