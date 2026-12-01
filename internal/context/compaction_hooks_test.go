package context

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"gokin/internal/chat"
	"gokin/internal/config"
	"gokin/internal/testkit"
	"google.golang.org/genai"
)

func compactionLifecycleFixture(t *testing.T, count int) (*ContextManager, *testkit.MockClient) {
	t.Helper()
	session := chat.NewSession()
	history := make([]*genai.Content, count)
	for i := range history {
		role := genai.Role(genai.RoleUser)
		if i%2 == 1 {
			role = genai.RoleModel
		}
		history[i] = genai.NewContentFromText(fmt.Sprintf("message %d %s", i, strings.Repeat("context ", 40)), role)
	}
	session.SetHistory(history)
	mock := testkit.NewMockClient().EnqueueText("Generated summary preserving deployment and migration constraints.")
	manager := NewContextManager(t.Context(), session, mock, &config.ContextConfig{EnableAutoSummary: true, AutoCompactThreshold: 0.9})
	manager.SetSummaryStrategy(SummaryStrategy{InitialMessageCount: 2, RecentMessageCount: 2, MinMessagesForSummary: 2, MaxHistorySize: 1000})
	t.Cleanup(manager.Close)
	return manager, mock
}

func TestCompactionLifecycleManualAutoAndIncremental(t *testing.T) {
	for _, mode := range []string{"manual", "auto", "incremental"} {
		t.Run(mode, func(t *testing.T) {
			count := 20
			if mode == "incremental" {
				count = 80
			}
			manager, mock := compactionLifecycleFixture(t, count)
			var before, after int
			closed := false
			guide := strings.Repeat("界", 10000)
			manager.SetCompactionHooks(CompactionHooks{
				Before: func(ctx context.Context, event CompactionEvent) (CompactionPreparation, error) {
					before++
					if event.SessionID != manager.session.GetID() || event.Trigger == "manual" != (mode == "manual") {
						t.Fatalf("wrong event %#v", event)
					}
					if mode == "manual" && (event.CustomInstructions == nil || *event.CustomInstructions != "keep API contracts") || mode != "manual" && event.CustomInstructions != nil {
						t.Fatalf("custom instructions %#v", event)
					}
					return CompactionPreparation{Context: ctx, Instructions: guide, Close: func() { closed = true }}, nil
				},
				After: func(ctx context.Context, event CompactionEvent) {
					after++
					if closed || len(manager.session.GetHistory()) >= count || !strings.Contains(event.Summary, "Generated summary") {
						t.Fatalf("post before commit/after cleanup: %#v", event)
					}
				},
			})
			var err error
			switch mode {
			case "manual":
				err = manager.ForceSummarizeWithInstructions(t.Context(), "keep API contracts")
			case "auto":
				err = manager.OptimizeContext(t.Context())
			default:
				err = manager.IncrementalCompact(t.Context())
			}
			if err != nil || before != 1 || after != 1 || !closed {
				t.Fatalf("before=%d after=%d closed=%t err=%v", before, after, closed, err)
			}
			calls := mock.Calls()
			if len(calls) != 1 || !strings.Contains(calls[0].Message, guide) || mode == "manual" && !strings.Contains(calls[0].Message, "keep API contracts") {
				t.Fatal("summary lost hook/custom guidance")
			}
		})
	}
}

func TestCompactionLifecycleBlockAndFailedCommitHaveNoPost(t *testing.T) {
	for _, scenario := range []string{"blocked", "provider failed", "commit failed", "history changed", "conversation changed"} {
		t.Run(scenario, func(t *testing.T) {
			manager, mock := compactionLifecycleFixture(t, 20)
			originalVersion := manager.session.GetVersion()
			var after int
			closed := false
			manager.SetCompactionHooks(CompactionHooks{
				Before: func(ctx context.Context, event CompactionEvent) (CompactionPreparation, error) {
					prepared := CompactionPreparation{Context: ctx, Close: func() { closed = true }}
					if scenario == "blocked" {
						return prepared, CompactionBlock("keep this conversation")
					}
					if scenario == "conversation changed" {
						manager.session.RestoreFromState(chat.NewSession().GetState())
					}
					return prepared, nil
				},
				After: func(context.Context, CompactionEvent) { after++ },
			})
			if scenario == "provider failed" {
				replacement := testkit.NewMockClient().EnqueueError(errors.New("provider unavailable"))
				manager.summarizer.SetClient(replacement)
				mock = replacement
			}
			if scenario == "commit failed" {
				manager.SetCompactionCommitter(func(context.Context, []*genai.Content, int64, int, string) ([]*genai.Content, bool, error) {
					return nil, false, errors.New("archive unavailable")
				})
			}
			if scenario == "history changed" {
				manager.summarizer.SetClient(&versionBumpingClient{MockClient: mock, sess: manager.session})
			}
			err := manager.ForceSummarize(t.Context())
			if after != 0 || !closed {
				t.Fatalf("post=%d closed=%t", after, closed)
			}
			if scenario == "history changed" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil {
				t.Fatal("failure claimed success")
			}
			if scenario == "blocked" && (!errors.Is(err, ErrCompactionBlocked) || len(mock.Calls()) != 0 || manager.session.GetVersion() != originalVersion) {
				t.Fatal("blocked compaction sent model request or changed history")
			}
			if scenario == "conversation changed" && (!errors.Is(err, ErrCompactionSessionChanged) || len(mock.Calls()) != 0) {
				t.Fatal("stale lifecycle sent another conversation to model")
			}
		})
	}
}

func TestCompactionHookGuidanceInvalidatesSummaryCache(t *testing.T) {
	manager, mock := compactionLifecycleFixture(t, 20)
	original := manager.session.GetHistory()
	guide := "preserve one"
	manager.SetCompactionHooks(CompactionHooks{Before: func(ctx context.Context, _ CompactionEvent) (CompactionPreparation, error) {
		return CompactionPreparation{Context: ctx, Instructions: guide}, nil
	}})
	if err := manager.ForceSummarize(t.Context()); err != nil {
		t.Fatal(err)
	}
	manager.session.SetHistory(original)
	if err := manager.ForceSummarize(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(mock.Calls()) != 1 {
		t.Fatal("same guidance did not reuse cache")
	}
	manager.session.SetHistory(original)
	guide = "preserve two"
	mock.EnqueueText("A different generated summary preserving the second set of constraints.")
	if err := manager.ForceSummarize(t.Context()); err != nil {
		t.Fatal(err)
	}
	calls := mock.Calls()
	if len(calls) != 2 || !strings.Contains(calls[1].Message, "preserve two") {
		t.Fatal("different guidance reused old summary")
	}
}

func TestCompactionEmergencyHookRefusalCancellationAndStaleHistory(t *testing.T) {
	for _, mode := range []string{"allow", "block", "cancel", "new session", "new history", "commit error"} {
		t.Run(mode, func(t *testing.T) {
			manager, mock := compactionLifecycleFixture(t, 20)
			manager.tokenCounter.SetConfig(&config.ContextConfig{MaxInputTokens: 1000})
			version := manager.session.GetVersion()
			before, after := 0, 0
			closed := false
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			manager.SetCompactionHooks(CompactionHooks{Before: func(ctx context.Context, event CompactionEvent) (CompactionPreparation, error) {
				before++
				if event.Trigger != "auto" || event.CustomInstructions != nil {
					t.Fatalf("wrong event: %#v", event)
				}
				prepared := CompactionPreparation{Context: ctx, Close: func() { closed = true }}
				switch mode {
				case "block":
					return prepared, CompactionBlock("retain history")
				case "cancel":
					cancel()
				case "new session":
					manager.session.RestoreFromState(chat.NewSession().GetState())
				case "new history":
					manager.session.AddUserMessage("concurrent turn")
				}
				return prepared, nil
			}, After: func(context.Context, CompactionEvent) { after++ }})
			if mode == "commit error" {
				manager.SetCompactionCommitter(func(context.Context, []*genai.Content, int64, int, string) ([]*genai.Content, bool, error) {
					return nil, false, errors.New("archive failed")
				})
			}
			removed, err := manager.EmergencyTruncateWithContext(ctx)
			if before != 1 || after != 0 || !closed || len(mock.Calls()) != 0 {
				t.Fatalf("before=%d after=%d closed=%v model=%d", before, after, closed, len(mock.Calls()))
			}
			switch mode {
			case "allow":
				if err != nil || removed <= 0 {
					t.Fatalf("did not compact: %d %v", removed, err)
				}
			case "block":
				if !errors.Is(err, ErrCompactionBlocked) || manager.session.GetVersion() != version {
					t.Fatalf("refusal changed history: %v", err)
				}
			case "cancel":
				if !errors.Is(err, context.Canceled) || manager.session.GetVersion() != version {
					t.Fatalf("cancellation changed history: %v", err)
				}
			case "new session":
				if !errors.Is(err, ErrCompactionSessionChanged) || len(manager.session.GetHistory()) != 0 {
					t.Fatalf("new session overwritten: %v", err)
				}
			case "new history":
				if err != nil || removed != 0 || len(manager.session.GetHistory()) != 21 {
					t.Fatalf("concurrent turn overwritten: %v", err)
				}
			case "commit error":
				if err == nil || removed != 0 || manager.session.GetVersion() != version {
					t.Fatalf("commit failed silently: %v", err)
				}
			}
		})
	}
}
