package context

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"google.golang.org/genai"
)

var ErrCompactionBlocked = errors.New("compaction blocked by hook")
var ErrCompactionSessionChanged = errors.New("compaction conversation changed")

type CompactionEvent struct {
	SessionID          string
	Trigger            string
	CustomInstructions *string
	Summary            string
}

type CompactionPreparation struct {
	Context      context.Context
	Instructions string
	Close        func()
}

type CompactionHooks struct {
	Before func(context.Context, CompactionEvent) (CompactionPreparation, error)
	After  func(context.Context, CompactionEvent)
}

type compactionRequestKey struct{}
type compactionRequest struct{ custom *string }

type compactionHookRun struct {
	ctx          context.Context
	event        CompactionEvent
	instructions string
	close        func()
	after        func(context.Context, CompactionEvent)
}

func (m *ContextManager) SetCompactionHooks(hooks CompactionHooks) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.compactionHooks = hooks
}

func (m *ContextManager) beginCompactionHooks(ctx context.Context, sessionID string) (*compactionHookRun, error) {
	event := CompactionEvent{SessionID: sessionID, Trigger: "auto"}
	if request, manual := ctx.Value(compactionRequestKey{}).(compactionRequest); manual {
		event.Trigger, event.CustomInstructions = "manual", request.custom
	}
	m.mu.RLock()
	hooks := m.compactionHooks
	m.mu.RUnlock()
	run := &compactionHookRun{ctx: ctx, event: event, close: func() {}, after: hooks.After}
	if event.CustomInstructions != nil {
		run.instructions = *event.CustomInstructions
	}
	if hooks.Before != nil {
		prepared, err := hooks.Before(ctx, event)
		if err != nil {
			if prepared.Close != nil {
				prepared.Close()
			}
			return nil, err
		}
		if prepared.Context != nil {
			run.ctx = prepared.Context
		}
		if prepared.Close != nil {
			run.close = prepared.Close
		}
		if prepared.Instructions != "" {
			if run.instructions != "" {
				run.instructions += "\n\n"
			}
			run.instructions += prepared.Instructions
		}
	}
	if err := run.ctx.Err(); err != nil {
		run.close()
		return nil, err
	}
	return run, nil
}

func (r *compactionHookRun) complete(summary *genai.Content) {
	if r.after == nil {
		return
	}
	event := r.event
	var parts []string
	if summary != nil {
		for _, part := range summary.Parts {
			if part != nil && part.Text != "" {
				parts = append(parts, part.Text)
			}
		}
	}
	event.Summary = strings.Join(parts, "\n")
	r.after(r.ctx, event)
}

func compactionCacheKey(messages []*genai.Content, instructions string) string {
	key := HashMessages(messages)
	if instructions == "" {
		return key
	}
	digest := sha256.Sum256([]byte(key + "\x00" + instructions))
	return hex.EncodeToString(digest[:])
}

// ForceSummarizeWithInstructions is the manual /compact entry point. Automatic
// attempts do not inherit its trigger or instructions through background work.
func (m *ContextManager) ForceSummarizeWithInstructions(ctx context.Context, instructions string) error {
	var custom *string
	if instructions != "" {
		copy := instructions
		custom = &copy
	}
	ctx = context.WithValue(ctx, compactionRequestKey{}, compactionRequest{custom: custom})
	if m.summarizer == nil {
		return ErrSummarizerUnavailable
	}
	started, err := m.tryOptimizeContext(ctx)
	if !started {
		return ErrSummarizationInProgress
	}
	return err
}

func CompactionBlock(reason string) error {
	if strings.TrimSpace(reason) == "" {
		return ErrCompactionBlocked
	}
	return fmt.Errorf("%w: %s", ErrCompactionBlocked, reason)
}
