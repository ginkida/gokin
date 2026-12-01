package context

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"gokin/internal/chat"
	"gokin/internal/client"
	"gokin/internal/config"
	"gokin/internal/testkit"
	"google.golang.org/genai"
)

type recoveryFailureClient struct {
	*testkit.MockClient
	before func()
}

func (c *recoveryFailureClient) SendMessage(context.Context, string) (*client.StreamingResponse, error) {
	if c.before != nil {
		c.before()
	}
	return nil, errors.New("summary provider unavailable")
}

func TestContextLimitRecoverySingleLifecycle(t *testing.T) {
	for _, mode := range []string{"summary", "provider failed", "oversized summary", "no summarizer", "block", "cancel", "archive failed", "concurrent turn", "failed summary concurrent turn", "failed summary new session", "busy"} {
		t.Run(mode, func(t *testing.T) {
			m, mock := compactionLifecycleFixture(t, 20)
			m.tokenCounter.SetConfig(&config.ContextConfig{MaxInputTokens: 1000})
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			before, after, closed := 0, 0, false
			m.SetCompactionHooks(CompactionHooks{Before: func(ctx context.Context, event CompactionEvent) (CompactionPreparation, error) {
				before++
				if event.Trigger != "auto" || event.CustomInstructions != nil {
					t.Fatalf("wrong recovery event: %#v", event)
				}
				prepared := CompactionPreparation{Context: ctx, Instructions: "KEEP_RECOVERY_DECISIONS", Close: func() { closed = true }}
				if mode == "block" {
					return prepared, CompactionBlock("retain original")
				}
				if mode == "cancel" {
					cancel()
				}
				return prepared, nil
			}, After: func(ctx context.Context, event CompactionEvent) {
				after++
				if closed || !strings.Contains(event.Summary, "Generated summary") {
					t.Fatalf("wrong post: %#v closed=%t", event, closed)
				}
			}})
			switch mode {
			case "provider failed":
				m.summarizer.SetClient(&recoveryFailureClient{MockClient: mock})
			case "oversized summary":
				mock = testkit.NewMockClient().EnqueueText(strings.Repeat("Unhelpful summary ", 5000))
				m.summarizer.SetClient(mock)
			case "no summarizer":
				m.summarizer = nil
			case "archive failed":
				m.SetCompactionCommitter(func(context.Context, []*genai.Content, int64, int, string) ([]*genai.Content, bool, error) {
					return nil, false, errors.New("archive unavailable")
				})
			case "concurrent turn":
				m.summarizer.SetClient(&versionBumpingClient{MockClient: mock, sess: m.session})
			case "failed summary concurrent turn":
				m.summarizer.SetClient(&recoveryFailureClient{MockClient: mock, before: func() { m.session.AddUserMessage("concurrent turn") }})
			case "failed summary new session":
				m.summarizer.SetClient(&recoveryFailureClient{MockClient: mock, before: func() { m.session.RestoreFromState(chat.NewSession().GetState()) }})
			case "busy":
				// The gate is held for the whole call: recovery waits for the
				// in-flight compaction and gives up only with its caller.
				finish, _ := m.beginSummarization()
				defer finish()
				var stop context.CancelFunc
				ctx, stop = context.WithTimeout(ctx, 50*time.Millisecond)
				defer stop()
			}
			originalVersion := m.session.GetVersion()
			result, err := m.RecoverFromContextLimit(ctx)
			if mode == "busy" {
				if !errors.Is(err, context.DeadlineExceeded) || before != 0 || closed {
					t.Fatalf("busy recovery ran: %#v %v", result, err)
				}
				return
			}
			if before != 1 || !closed {
				t.Fatalf("lifecycle repeated/leaked: before=%d closed=%t", before, closed)
			}
			switch mode {
			case "summary":
				if err != nil || !result.Changed || !result.Summarized || after != 1 {
					t.Fatalf("summary failed: %#v after=%d %v", result, after, err)
				}
				if calls := mock.Calls(); len(calls) != 1 || !strings.Contains(calls[0].Message, "KEEP_RECOVERY_DECISIONS") {
					t.Fatal("recovery did not use guidance")
				}
			case "provider failed", "oversized summary", "no summarizer":
				if err != nil || !result.Changed || result.Summarized || result.Removed <= 0 || after != 0 {
					t.Fatalf("wrong fallback: %#v after=%d %v", result, after, err)
				}
			case "concurrent turn", "failed summary concurrent turn":
				if err != nil || result.Changed || after != 0 || len(m.session.GetHistory()) != 21 {
					t.Fatalf("concurrent history truncated: %#v %v", result, err)
				}
			default:
				if err == nil || result.Changed || after != 0 {
					t.Fatalf("failure claimed recovery: %#v %v", result, err)
				}
				if mode == "block" && (!errors.Is(err, ErrCompactionBlocked) || len(mock.Calls()) != 0) {
					t.Fatal("blocked summary invoked provider")
				}
				if mode == "cancel" && !errors.Is(err, context.Canceled) {
					t.Fatal(err)
				}
				if mode == "failed summary new session" {
					if !errors.Is(err, ErrCompactionSessionChanged) || len(m.session.GetHistory()) != 0 {
						t.Fatal("fallback edited new session")
					}
				} else if m.session.GetVersion() != originalVersion {
					t.Fatal("failed recovery mutated history")
				}
			}
		})
	}
}

// A background compaction that is still running when the provider rejects the
// request must be waited for and reused, not turned into a failed turn.
func TestContextLimitRecoveryReusesInFlightCompaction(t *testing.T) {
	m, mock := compactionLifecycleFixture(t, 20)
	m.tokenCounter.SetConfig(&config.ContextConfig{MaxInputTokens: 1000})
	hooks := 0
	m.SetCompactionHooks(CompactionHooks{Before: func(ctx context.Context, _ CompactionEvent) (CompactionPreparation, error) {
		hooks++
		return CompactionPreparation{Context: ctx}, nil
	}})
	history := m.session.GetHistory()
	finish, started := m.beginSummarization()
	if !started {
		t.Fatal("gate already held")
	}
	go func() {
		time.Sleep(30 * time.Millisecond)
		m.session.SetHistory(history[len(history)-4:])
		finish()
	}()
	result, err := m.RecoverFromContextLimit(t.Context())
	if err != nil || !result.Changed || !result.Summarized || result.Removed != len(history)-4 {
		t.Fatalf("in-flight compaction not reused: %#v %v", result, err)
	}
	if hooks != 0 || len(mock.Calls()) != 0 {
		t.Fatalf("recovery compacted again: hooks=%d calls=%d", hooks, len(mock.Calls()))
	}
}
