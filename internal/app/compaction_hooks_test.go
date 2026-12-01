package app

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gokin/internal/chat"
	appcontext "gokin/internal/context"
	"gokin/internal/testkit"
	"google.golang.org/genai"
)

func compactionAppFixture(t *testing.T, pre string) (*App, *testkit.MockClient) {
	t.Helper()
	a := newRewindApp(t)
	history := make([]*genai.Content, 20)
	for i := range history {
		role := genai.Role(genai.RoleUser)
		if i%2 != 0 {
			role = genai.RoleModel
		}
		history[i] = genai.NewContentFromText(strings.Repeat("technical decisions and original context ", 20), role)
	}
	a.session.SetHistory(history)
	mock := testkit.NewMockClient().EnqueueText("Generated compact summary preserving the technical decisions.")
	wireTestCompaction(t, a, mock)
	installSessionStartSettings(t, a)
	data, err := json.Marshal(map[string]any{"hooks": map[string]any{
		"PreCompact":  []any{sessionStartCommand("manual|auto", pre)},
		"PostCompact": []any{sessionStartCommand("manual|auto", `cat > post-input.json; printf '%s' '{"decision":"block","continue":false,"systemMessage":"IGNORE_POST_CONTROL"}'`)},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(a.workDir, ".claude/settings.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	a.contextManager.SetCompactionHooks(appcontext.CompactionHooks{Before: a.prepareCompactionHooks, After: a.completeCompactionHooks})
	return a, mock
}

func readCompactionInput(t *testing.T, a *App, name string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(a.workDir, name))
	if err != nil {
		t.Fatal(err)
	}
	var input map[string]any
	if err = json.Unmarshal(data, &input); err != nil {
		t.Fatal(err)
	}
	return input
}

func TestCompactionAppHooksCommitAndPayload(t *testing.T) {
	for _, trigger := range []string{"manual", "auto"} {
		t.Run(trigger, func(t *testing.T) {
			a, mock := compactionAppFixture(t, `cat > pre-input.json; printf '%s' 'HOOK_GUIDANCE'`)
			var err error
			if trigger == "manual" {
				err = a.contextManager.ForceSummarizeWithInstructions(t.Context(), "preserve API contracts")
			} else {
				err = a.contextManager.OptimizeContext(t.Context())
			}
			if err != nil {
				t.Fatal(err)
			}
			pre := readCompactionInput(t, a, "pre-input.json")
			post := readCompactionInput(t, a, "post-input.json")
			if pre["trigger"] != trigger || post["trigger"] != trigger || pre["session_id"] != a.session.GetID() || post["session_id"] != a.session.GetID() {
				t.Fatalf("wrong ownership/trigger: pre=%v post=%v", pre, post)
			}
			if trigger == "manual" && pre["custom_instructions"] != "preserve API contracts" || trigger == "auto" && pre["custom_instructions"] != nil {
				t.Fatalf("wrong instructions: %v", pre)
			}
			calls := mock.Calls()
			if len(calls) != 1 || !strings.Contains(calls[0].Message, "HOOK_GUIDANCE") || trigger == "manual" && !strings.Contains(calls[0].Message, "preserve API contracts") {
				t.Fatal("summary lost guidance")
			}
			if !strings.Contains(post["compact_summary"].(string), "Generated compact summary") || len(a.session.GetHistory()) >= 20 {
				t.Fatal("post did not observe successful compaction")
			}
			for _, message := range a.session.GetHistory() {
				for _, part := range message.Parts {
					if part != nil && strings.Contains(part.Text, "IGNORE_POST_CONTROL") {
						t.Fatal("post control leaked into conversation")
					}
				}
			}
		})
	}
}

func TestCompactionAppHookBlocksBeforeModel(t *testing.T) {
	for _, pre := range []string{`cat >/dev/null; printf '%s' '{"decision":"block","reason":"retain original"}'`, `cat >/dev/null; printf '%s' 'retain original' >&2; exit 2`} {
		t.Run(pre, func(t *testing.T) {
			a, mock := compactionAppFixture(t, pre)
			version := a.session.GetVersion()
			err := a.contextManager.ForceSummarize(t.Context())
			if !errors.Is(err, appcontext.ErrCompactionBlocked) || len(mock.Calls()) != 0 || version != a.session.GetVersion() {
				t.Fatalf("block failed: %v", err)
			}
			if _, err = os.Stat(filepath.Join(a.workDir, "post-input.json")); !os.IsNotExist(err) {
				t.Fatal("post ran after rejected compaction")
			}
		})
	}
}

func TestCompactionAppHookCancellationAndConversationFence(t *testing.T) {
	for _, mode := range []string{"cancel", "new conversation"} {
		t.Run(mode, func(t *testing.T) {
			a, mock := compactionAppFixture(t, `cat >/dev/null; touch pre-started; while [ ! -f pre-release ]; do sleep 0.02; done; printf guidance`)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- a.contextManager.ForceSummarize(ctx) }()
			waitSessionStartFile(t, filepath.Join(a.workDir, "pre-started"))
			if mode == "cancel" {
				cancel()
			} else {
				fresh := chat.NewSession()
				fresh.AddUserMessage("new conversation must survive")
				a.sessionLeaseMu.Lock()
				err := a.session.RestoreFromState(fresh.GetState())
				a.recoveryEpoch.Add(1)
				a.sessionLeaseMu.Unlock()
				if err != nil {
					t.Fatal(err)
				}
				if err = os.WriteFile(filepath.Join(a.workDir, "pre-release"), nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			select {
			case err := <-done:
				if err == nil || mode == "cancel" && !errors.Is(err, context.Canceled) || mode != "cancel" && !errors.Is(err, appcontext.ErrCompactionSessionChanged) {
					t.Fatalf("unexpected result: %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("compaction did not stop")
			}
			if len(mock.Calls()) != 0 {
				t.Fatal("stale/canceled hook sent a model request")
			}
			if mode != "cancel" && len(a.session.GetHistory()) != 1 {
				t.Fatal("stale compaction changed new conversation")
			}
			if _, err := os.Stat(filepath.Join(a.workDir, "post-input.json")); !os.IsNotExist(err) {
				t.Fatal("post ran after cancellation/stale session")
			}
		})
	}
}
