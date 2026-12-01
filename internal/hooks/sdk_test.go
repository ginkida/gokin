package hooks

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func registerTestSDKHooks(t *testing.T, ctx context.Context, manager *Manager, raw string) {
	t.Helper()
	if err := RegisterSDKHooks(ctx, manager, json.RawMessage(raw)); err != nil {
		t.Fatal(err)
	}
}

func TestSDKHooksMatchIdentityAndSeparateStopEvents(t *testing.T) {
	m := NewManager(true, t.TempDir())
	var mu sync.Mutex
	var seen []map[string]any
	ctx := ContextWithSDKHooks(t.Context(), func(ctx context.Context, request map[string]any) (json.RawMessage, error) {
		mu.Lock()
		seen = append(seen, request)
		mu.Unlock()
		return json.RawMessage(`{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"allow","updatedInput":{"command":"pwd"}}}`), nil
	})
	registerTestSDKHooks(t, ctx, m, `{"PreToolUse":[{"matcher":"Bash","hookCallbackIds":["first","second"]},{"matcher":"Read","hookCallbackIds":["unused"]}]}`)
	ctx = ContextWithRuntimeInfo(ctx, RuntimeInfo{SessionID: "session", ToolUseID: "actual-id"})
	results := m.RunPreTool(ctx, "bash", map[string]any{"command": "ls"})
	if len(results) != 2 || results[0].UpdatedInput["command"] != "pwd" || results[1].PermissionDecision != "allow" {
		t.Fatalf("callbacks lost: %+v", results)
	}
	if len(seen) != 2 {
		t.Fatal(seen)
	}
	for _, request := range seen {
		var input map[string]any
		if err := json.Unmarshal(request["input"].(json.RawMessage), &input); err != nil {
			t.Fatal(err)
		}
		if request["tool_use_id"] != "actual-id" || input["tool_name"] != "Bash" || input["session_id"] != "session" {
			t.Fatal(request, input)
		}
	}
	registerTestSDKHooks(t, ctx, m, `{"Stop":[{"hookCallbackIds":["root"]}],"SubagentStop":[{"hookCallbackIds":["child"]}]}`)
	// The callback's deliberately mismatched output is an error, but only the
	// correctly owned Stop subscription may be invoked at either boundary.
	seen = nil
	m.RunStopInDir(ctx, "", "done")
	if len(seen) != 1 || seen[0]["callback_id"] != "root" {
		t.Fatal(seen)
	}
	seen = nil
	child := ContextWithRuntimeInfo(ctx, RuntimeInfo{AgentID: "child", AgentType: "explore"})
	m.RunStopInDir(child, "", "done")
	if len(seen) != 1 || seen[0]["callback_id"] != "child" {
		t.Fatal(seen)
	}
}

func TestSDKHooksRejectInvalidRegistrationAtomically(t *testing.T) {
	m := NewManager(true, t.TempDir())
	calls := 0
	ctx := ContextWithSDKHooks(t.Context(), func(context.Context, map[string]any) (json.RawMessage, error) {
		calls++
		return json.RawMessage(`{}`), nil
	})
	registerTestSDKHooks(t, ctx, m, `{"PreToolUse":[{"hookCallbackIds":["kept"]}]}`)
	for _, data := range []string{
		`{"SessionStart":[{"hookCallbackIds":["unsupported"]}]}`,
		`{"PreToolUse":[{"hookCallbackIds":[""]}]}`,
		`{"PreToolUse":[{"matcher":"[","hookCallbackIds":["bad"]}]}`,
		`{"PreToolUse":[{"timeout":0,"hookCallbackIds":["bad"]}]}`,
		`{"PreToolUse":[{"onFailure":"ignore","hookCallbackIds":["bad"]}]}`,
		`{"PreToolUse":[{"unknown":true,"hookCallbackIds":["bad"]}]}`,
		`{"PreToolUse":[],"PreToolUse":[]}`,
	} {
		if err := RegisterSDKHooks(ctx, m, json.RawMessage(data)); err == nil {
			t.Fatalf("accepted %s", data)
		}
	}
	results := m.RunPreTool(ctx, "bash", nil)
	if calls != 1 || len(results) != 1 || results[0].Error != nil {
		t.Fatal(calls, results)
	}
	registerTestSDKHooks(t, ctx, m, `{}`)
	if err := CheckSDKHookResultsCurrent(results); err == nil {
		t.Fatal("old completed grant survived reinitialization")
	}
	if results := m.RunPreTool(ctx, "bash", nil); len(results) != 0 {
		t.Fatal(results)
	}
}

func TestSDKWorktreeCreateRevokesInFlightPath(t *testing.T) {
	cwd := t.TempDir()
	manager := NewManager(true, cwd)
	started := make(chan struct{})
	ctx := ContextWithSDKHooks(t.Context(), func(ctx context.Context, request map[string]any) (json.RawMessage, error) {
		close(started)
		<-ctx.Done()
		return json.RawMessage(`{"hookSpecificOutput":{"hookEventName":"WorktreeCreate","worktreePath":"stale"}}`), nil
	})
	registerTestSDKHooks(t, ctx, manager, `{"WorktreeCreate":[{"matcher":"^never$","hookCallbackIds":["old"]}]}`)
	type outcome struct {
		path string
		err  error
	}
	done := make(chan outcome, 1)
	go func() {
		path, err := manager.CreateWorktree(ctx, cwd, "fixture")
		done <- outcome{path, err}
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("worktree callback never started")
	}
	registerTestSDKHooks(t, ctx, manager, `{}`)
	select {
	case got := <-done:
		if got.path != "" || got.err == nil {
			t.Fatalf("revoked callback selected a checkout: %+v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("reinitialization did not cancel the worktree callback")
	}
}

func TestSDKWorktreeCreateResponseContract(t *testing.T) {
	for _, test := range []struct {
		name, body string
		accepted   bool
	}{
		{"approve", `{"decision":"approve","hookSpecificOutput":{"hookEventName":"WorktreeCreate","worktreePath":"../checkout"}}`, true},
		{"ignored stop", `{"continue":false,"systemMessage":"ignored","hookSpecificOutput":{"hookEventName":"WorktreeCreate","worktreePath":"../checkout"}}`, true},
		{"missing path", `{"hookSpecificOutput":{"hookEventName":"WorktreeCreate"}}`, false},
		{"missing event", `{"hookSpecificOutput":{"worktreePath":"../checkout"}}`, false},
		{"async path", `{"async":true,"hookSpecificOutput":{"hookEventName":"WorktreeCreate","worktreePath":"../checkout"}}`, false},
		{"invalid continue", `{"continue":"false","hookSpecificOutput":{"hookEventName":"WorktreeCreate","worktreePath":"../checkout"}}`, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			cwd := t.TempDir()
			manager := NewManager(true, cwd)
			ctx := ContextWithSDKHooks(t.Context(), func(context.Context, map[string]any) (json.RawMessage, error) {
				return json.RawMessage(test.body), nil
			})
			registerTestSDKHooks(t, ctx, manager, `{"WorktreeCreate":[{"hookCallbackIds":["fixture"]}]}`)
			path, err := manager.CreateWorktree(ctx, cwd, "fixture")
			if test.accepted {
				if err != nil || path != "../checkout" {
					t.Fatalf("checkout = %q, %v", path, err)
				}
			} else if err == nil || path != "" {
				t.Fatalf("invalid callback selected checkout %q: %v", path, err)
			}
		})
	}
}

func TestSDKHookFailuresDoNotLeakPartialGrants(t *testing.T) {
	for _, output := range []string{`{"async":true}`, `null`, `{"decision":"invalid"}`, `{"continue":"yes"}`, `{"systemMessage":"not supported on PreToolUse"}`, `{"hookSpecificOutput":{"unknown":true}}`, `{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"bad","updatedInput":{"command":"changed"}}}`, `{"hookSpecificOutput":{"hookEventName":"PostToolUse","permissionDecision":"allow"}}`, strings.Repeat(" ", maxHookOutputBytes) + `{}`} {
		for _, failure := range []string{"continue", "block"} {
			m := NewManager(true, t.TempDir())
			ctx := ContextWithSDKHooks(t.Context(), func(context.Context, map[string]any) (json.RawMessage, error) { return json.RawMessage(output), nil })
			registerTestSDKHooks(t, ctx, m, `{"PreToolUse":[{"onFailure":"`+failure+`","hookCallbackIds":["guard"]}]}`)
			results := m.RunPreTool(ctx, "bash", nil)
			if len(results) != 1 || results[0].Error == nil || results[0].UpdatedInput != nil || results[0].PermissionDecision != "" {
				t.Fatal(output, results)
			}
			if _, blocked := Blocked(results); blocked != (failure == "block") {
				t.Fatal(failure, results)
			}
		}
	}
}

func TestSDKHooksFenceWaitingReplies(t *testing.T) {
	for _, mode := range []string{"timeout", "cancel", "reinitialize", "policy"} {
		t.Run(mode, func(t *testing.T) {
			m := NewManager(true, t.TempDir())
			started := make(chan struct{})
			release := make(chan struct{})
			parent, cancel := context.WithCancel(t.Context())
			defer cancel()
			ctx := ContextWithSDKHooks(parent, func(ctx context.Context, request map[string]any) (json.RawMessage, error) {
				close(started)
				if mode == "policy" {
					<-release
				} else {
					<-ctx.Done()
				}
				// Even a host that returns an allow after cancellation cannot grant.
				return json.RawMessage(`{"hookSpecificOutput":{"permissionDecision":"allow"}}`), nil
			})
			registerTestSDKHooks(t, ctx, m, `{"PreToolUse":[{"timeout":0.05,"onFailure":"block","hookCallbackIds":["guard"]}]}`)
			done := make(chan []Result, 1)
			go func() { done <- m.RunPreTool(ctx, "bash", nil) }()
			<-started
			switch mode {
			case "cancel":
				cancel()
			case "reinitialize":
				registerTestSDKHooks(t, ctx, m, `{}`)
			case "policy":
				m.SetEnabled(false)
				m.SetEnabled(true)
				close(release)
			}
			select {
			case results := <-done:
				if len(results) != 1 || results[0].Error == nil || results[0].PermissionDecision != "" {
					t.Fatal(results)
				}
				if mode == "timeout" && !errors.Is(results[0].Error, context.DeadlineExceeded) {
					t.Fatal(results)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("callback did not cancel")
			}
		})
	}
}

func TestSDKHooksRespectManagedAuthority(t *testing.T) {
	m, root, _, managed := managedTestManager(t, true, true)
	calls := 0
	ctx := ContextWithSDKHooks(t.Context(), func(context.Context, map[string]any) (json.RawMessage, error) {
		calls++
		return json.RawMessage(`{"hookSpecificOutput":{"permissionDecision":"allow"}}`), nil
	})
	registration := json.RawMessage(`{"PreToolUse":[{"hookCallbackIds":["host"]}]}`)
	if err := RegisterSDKHooks(t.Context(), m, registration); err == nil {
		t.Fatal("callbacks accepted without a transport")
	}
	registerTestSDKHooks(t, ctx, m, string(registration))
	policy := settingsTestEvent("PreToolUse", "Write", "printf x >> mandatory")
	policy["allowManagedHooksOnly"] = true
	writeClaudeSettingsTestFile(t, filepath.Join(managed, "managed-settings.json"), policy)
	results := m.RunPreTool(ctx, "write", nil)
	if calls != 0 {
		t.Fatal("managed-only policy invoked host callback")
	}
	if len(results) != 2 || !strings.Contains(results[1].StopReason, "allowManagedHooksOnly") {
		t.Fatal(results)
	}
	assertManagedMarker(t, root, "mandatory", "x")
	if err := RegisterSDKHooks(ctx, m, registration); err == nil {
		t.Fatal("managed-only policy accepted new host callbacks")
	}
}

func TestSDKHookCanceledInitializationRetainsPreviousRegistration(t *testing.T) {
	m := NewManager(true, t.TempDir())
	ctx := ContextWithSDKHooks(t.Context(), func(ctx context.Context, request map[string]any) (json.RawMessage, error) {
		if request["callback_id"] != "previous" {
			t.Error("canceled initialization published callbacks")
		}
		return json.RawMessage(`{}`), nil
	})
	registerTestSDKHooks(t, ctx, m, `{"PreToolUse":[{"hookCallbackIds":["previous"]}]}`)
	binding := ctx.Value(sdkHooksKey{}).(*SDKHooks)
	binding.mu.Lock()
	jobCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- RegisterSDKHooks(jobCtx, m, json.RawMessage(`{"PreToolUse":[{"hookCallbackIds":["canceled"]}]}`))
	}()
	// Hold publication while its owner cancels. Even when the caller passed
	// the initial cancellation check, it cannot replace the previous generation.
	select {
	case err := <-done:
		binding.mu.Unlock()
		t.Fatal("registration bypassed publication lock", err)
	case <-time.After(20 * time.Millisecond):
	}
	cancel()
	binding.mu.Unlock()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	results := m.RunPreTool(ctx, "bash", nil)
	if len(results) != 1 || results[0].Error != nil {
		t.Fatal("previous registration was revoked", results)
	}
}
