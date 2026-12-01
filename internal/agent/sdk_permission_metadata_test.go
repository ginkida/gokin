package agent

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"gokin/internal/permission"
	"gokin/internal/tools"
	"google.golang.org/genai"
)

func TestSDKAgentPermissionPromptUsesChildInvocation(t *testing.T) {
	probe := &agentDontAskTool{name: "permission_probe"}
	registry := tools.NewRegistry()
	registry.MustRegister(probe)
	rules := permission.DefaultRules()
	rules.SetPolicy(probe.Name(), permission.LevelAsk)
	manager := permission.NewManager(rules, true)
	var actual permission.PromptInput
	manager.SetPromptHandler(func(ctx context.Context, request *permission.Request) (permission.Decision, error) {
		actual, _ = permission.PromptInputFromContext(ctx)
		return permission.DecisionAllow, nil
	})
	agent := NewAgent(AgentTypeGeneral, nil, registry, t.TempDir(), 2, "", manager, nil)
	ctx := permission.ContextWithPromptInput(t.Context(), permission.PromptInput{ToolUseID: "parent", ToolName: "task", Args: map[string]any{"prompt": "parent"}})
	result := agent.executeTool(ctx, &genai.FunctionCall{ID: "actual-child", Name: probe.Name(), Args: map[string]any{"value": "child"}})
	if !result.Success || probe.calls != 1 || actual.ToolUseID != "actual-child" || actual.ToolName != probe.Name() || actual.Args["value"] != "child" {
		t.Fatal(result, actual, probe.calls)
	}
}

func TestSDKAgentPlanReviewRevalidatesReplacement(t *testing.T) {
	work, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	registry := tools.NewRegistry()
	registry.MustRegister(tools.NewWriteTool(work))
	manager := permission.NewManager(nil, true)
	manager.SetSDKMode("plan")
	manager.SetRunToolRules(nil, []string{"edit(./blocked.txt)"})
	agent := NewAgent(AgentTypeGeneral, nil, registry, work, 2, "", manager, nil)
	for _, target := range []string{"changed.txt", "blocked.txt"} {
		calls := 0
		ctx := permission.ContextWithLocalSDKPlanMode(t.Context())
		ctx = permission.ContextWithPromptHandler(ctx, func(_ context.Context, req *permission.Request) (permission.Decision, error) {
			calls++
			if !req.PlanFileReview {
				t.Fatal("missing plan-mode review")
			}
			req.UpdatedInput = map[string]any{"file_path": filepath.Join(work, target), "content": "approved"}
			return permission.DecisionAllow, nil
		})
		result := agent.executeTool(ctx, &genai.FunctionCall{ID: target, Name: "write", Args: map[string]any{
			"file_path": filepath.Join(work, "original.txt"), "content": "original",
		}})
		if calls != 1 || result.Success != (target == "changed.txt") {
			t.Fatalf("unexpected delegated result for %s after %d prompts: %+v", target, calls, result)
		}
	}
	if data, err := os.ReadFile(filepath.Join(work, "changed.txt")); err != nil || string(data) != "approved" {
		t.Fatalf("replacement was not written: %q (%v)", data, err)
	}
	for _, target := range []string{"original.txt", "blocked.txt"} {
		if _, err := os.Stat(filepath.Join(work, target)); !os.IsNotExist(err) {
			t.Fatalf("unapproved file %s exists or could not be checked: %v", target, err)
		}
	}
}

func TestSDKAgentDefaultReviewRevalidatesReplacement(t *testing.T) {
	for _, target := range []string{"reviewed.txt", "blocked.txt", "revoked.txt"} {
		t.Run(target, func(t *testing.T) {
			work, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			registry := tools.NewRegistry()
			registry.MustRegister(tools.NewWriteTool(work))
			rules := permission.DefaultRules()
			rules.SetPolicy("write", permission.LevelAsk)
			manager := permission.NewManager(rules, true)
			manager.SetSDKMode("default")
			manager.SetRunToolRules(nil, []string{"edit(./blocked.txt)"})
			manager.SetPromptHandler(func(ctx context.Context, req *permission.Request) (permission.Decision, error) {
				return permission.PromptHandlerFromContext(ctx)(ctx, req)
			})
			child := NewAgent(AgentTypeGeneral, nil, registry, work, 2, "", manager, nil)
			if target == "revoked.txt" {
				child.SetOnToolActivity(func(_, _ string, _ map[string]any, status string, _ bool, _ string) {
					if status == "start" {
						deny := manager.GetRules()
						deny.SetPolicy("write", permission.LevelDeny)
						manager.SetRules(deny)
					}
				})
			}
			original := filepath.Join(work, "original.txt")
			replacement := filepath.Join(work, target)
			calls := 0
			ctx := permission.ContextWithPromptHandler(t.Context(), func(ctx context.Context, req *permission.Request) (permission.Decision, error) {
				calls++
				input, _ := permission.PromptInputFromContext(ctx)
				if req.PlanFileReview || input.ToolUseID != "child-write" || input.Args["file_path"] != original {
					t.Fatalf("unexpected default-mode request: %+v input=%+v", req, input)
				}
				req.UpdatedInput = map[string]any{"file_path": replacement, "content": "approved"}
				return permission.DecisionAllow, nil
			})
			call := &genai.FunctionCall{ID: "child-write", Name: "write", Args: map[string]any{
				"file_path": original, "content": "original",
			}}
			result := child.executeTool(ctx, call)
			if calls != 1 || call.Args["file_path"] != original || call.Args["content"] != "original" {
				t.Errorf("host prompts = %d, original call = %+v", calls, call.Args)
			}
			if _, err := os.Stat(original); !os.IsNotExist(err) {
				t.Errorf("unapproved original path was written: %v", err)
			}
			if target == "reviewed.txt" {
				if !result.Success || result.HookUpdatedInput["file_path"] != replacement {
					t.Errorf("approved replacement did not succeed: %+v", result)
				}
				assertFileContent(t, replacement, "approved")
			} else {
				if result.Success || result.PolicyBlock == nil || result.PolicyBlock.Kind != tools.PolicyBlockPermission {
					t.Errorf("replacement was not blocked by policy: %+v", result)
				}
				if _, err := os.Stat(replacement); !os.IsNotExist(err) {
					t.Errorf("unapproved replacement was written: %v", err)
				}
			}
		})
	}
}

func TestSDKAgentReplacementRejectsChangedBashScope(t *testing.T) {
	work, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(work, "other")
	if err := os.Mkdir(other, 0700); err != nil {
		t.Fatal(err)
	}
	registry := tools.NewRegistry()
	registry.MustRegister(tools.NewBashTool(work))
	rules := permission.DefaultRules()
	rules.SetPolicy("bash", permission.LevelAllow)
	manager := permission.NewManager(rules, true)
	manager.SetSDKMode("default")
	manager.SetLaunchToolRules(permission.RunToolRules{Ask: []string{"bash(echo original)"}})
	child := NewAgent(AgentTypeGeneral, nil, registry, work, 2, "", manager, nil)
	bash, _ := child.registry.Get("bash")
	calls := 0
	manager.SetPromptHandler(func(_ context.Context, req *permission.Request) (permission.Decision, error) {
		calls++
		bash.(*tools.BashTool).SetWorkspaceBoundary(other)
		req.UpdatedInput = map[string]any{"command": "pwd"}
		return permission.DecisionAllow, nil
	})
	result := child.executeTool(t.Context(), &genai.FunctionCall{ID: "child-bash", Name: "bash",
		Args: map[string]any{"command": "echo original"}})
	if calls != 1 || result.Success || result.PolicyBlock == nil ||
		result.PolicyBlock.Reason != "Execution scope changed after updated input approval" {
		t.Fatalf("changed Bash scope after %d prompts: %+v", calls, result)
	}
}
