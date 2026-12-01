package tools

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"gokin/internal/hooks"
	"gokin/internal/permission"
	"google.golang.org/genai"
)

func TestSDKUpdatedInputRevalidatesWithoutRepeatingHooks(t *testing.T) {
	for _, mode := range []string{"valid", "outside", "invalid", "cancel", "revoked", "late revoke"} {
		t.Run(mode, func(t *testing.T) {
			work, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			registry := NewRegistry()
			registry.MustRegister(NewWriteTool(work))
			e := NewExecutor(registry, nil, 3*time.Second)
			e.SetWorkDir(work)
			rules := permission.DefaultRules()
			rules.SetPolicy("write", permission.LevelAsk)
			manager := permission.NewManager(rules, true)
			e.SetPermissions(manager)
			if mode == "late revoke" {
				e.SetHandler(&ExecutionHandler{OnToolStart: func(string, map[string]any) {
					replacement := permission.DefaultRules()
					replacement.SetPolicy("write", permission.LevelDeny)
					manager.SetRules(replacement)
				}})
			}
			manager.SetPromptHandler(func(ctx context.Context, req *permission.Request) (permission.Decision, error) {
				return permission.PromptHandlerFromContext(ctx)(ctx, req)
			})
			hookManager := hooks.NewManager(true, work)
			hookManager.AddHook(&hooks.Hook{Name: "count", Type: hooks.PreTool, ToolName: "write", Enabled: true, Command: "printf x >> hook-count"})
			e.SetHooks(hookManager)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			prompts := 0
			target := filepath.Join(work, "replacement.txt")
			ctx = permission.ContextWithPromptHandler(ctx, func(ctx context.Context, req *permission.Request) (permission.Decision, error) {
				prompts++
				req.UpdatedInput = map[string]any{"file_path": target, "content": "replacement"}
				if mode == "outside" {
					req.UpdatedInput["file_path"] = filepath.Join(filepath.Dir(work), "outside.txt")
				}
				if mode == "invalid" {
					req.UpdatedInput["file_path"] = 42
				}
				if mode == "cancel" {
					cancel()
				}
				if mode == "revoked" {
					replacement := permission.DefaultRules()
					replacement.SetPolicy("write", permission.LevelDeny)
					manager.SetRules(replacement)
				}
				return permission.DecisionAllow, nil
			})
			original := filepath.Join(work, "original.txt")
			call := &genai.FunctionCall{ID: "write-original-id", Name: "write", Args: map[string]any{"file_path": original, "content": "original"}}
			result := e.executeTool(ctx, call)
			if prompts != 1 {
				t.Fatalf("prompt repeated: %d (%s)", prompts, result.Error)
			}
			if data, err := os.ReadFile(filepath.Join(work, "hook-count")); err != nil || string(data) != "x" {
				t.Fatalf("pre-hook repeated: %q %v", data, err)
			}
			if call.Args["file_path"] != original || call.Args["content"] != "original" {
				t.Fatal("original model call mutated")
			}
			if _, err := os.Stat(original); !os.IsNotExist(err) {
				t.Fatal("original call executed")
			}
			if mode == "valid" {
				data, err := os.ReadFile(target)
				if !result.Success || err != nil || string(data) != "replacement" {
					t.Fatalf("rewrite failed: %+v %v", result, err)
				}
			} else {
				if result.Success {
					t.Fatalf("invalid authority succeeded: %+v", result)
				}
				for _, path := range []string{target, filepath.Join(filepath.Dir(work), "outside.txt")} {
					if _, err := os.Stat(path); !os.IsNotExist(err) {
						t.Fatalf("unexpected mutation: %s", path)
					}
				}
			}
		})
	}
}

func TestSDKUpdatedInputRejectsChangedBashExecutionScope(t *testing.T) {
	for _, mode := range []string{"cwd", "env"} {
		t.Run(mode, func(t *testing.T) {
			work, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			other, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			bash := NewBashTool(work)
			registry := NewRegistry()
			registry.MustRegister(bash)
			e := NewExecutor(registry, nil, time.Second)
			e.SetWorkDir(work)
			rules := permission.DefaultRules()
			rules.SetPolicy("bash", permission.LevelAsk)
			manager := permission.NewManager(rules, true)
			e.SetPermissions(manager)
			manager.SetPromptHandler(func(ctx context.Context, req *permission.Request) (permission.Decision, error) {
				return permission.PromptHandlerFromContext(ctx)(ctx, req)
			})
			ctx := permission.ContextWithPromptHandler(t.Context(), func(ctx context.Context, req *permission.Request) (permission.Decision, error) {
				req.UpdatedInput = map[string]any{"command": "printf updated > changed.txt"}
				if mode == "cwd" {
					bash.session.SetWorkDir(other)
				} else if err := bash.session.SetEnv("SDK_CHANGED_SCOPE", "yes"); err != nil {
					t.Fatal(err)
				}
				return permission.DecisionAllow, nil
			})
			result := e.executeTool(ctx, &genai.FunctionCall{ID: "scope-test", Name: "bash", Args: map[string]any{"command": "printf original > original.txt"}})
			if result.Success || result.PolicyBlock == nil {
				t.Fatalf("changed scope authorized: %+v", result)
			}
			for _, dir := range []string{work, other} {
				for _, name := range []string{"changed.txt", "original.txt"} {
					if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
						t.Fatal("unexpected execution", dir, name)
					}
				}
			}
		})
	}
}
