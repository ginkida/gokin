package context

import (
	"context"
	"errors"
	"runtime"
)

type summaryGenerationError struct{ error }

func (e *summaryGenerationError) Unwrap() error { return e.error }

var errCompactionNoReduction = errors.New("compaction summary did not reduce context")

// ContextRecoveryResult distinguishes an actual compaction from a concurrent
// turn winning the history CAS. A skipped commit must not trigger a retry.
type ContextRecoveryResult struct {
	Changed    bool
	Summarized bool
	Removed    int
}

// RecoverFromContextLimit owns one bounded recovery operation, including the
// hook authorization, summary and optional hard fallback. It never retries the
// original request itself and never emits PostCompact for hard truncation.
func (m *ContextManager) RecoverFromContextLimit(ctx context.Context) (ContextRecoveryResult, error) {
	var result ContextRecoveryResult
	// A background compaction started by PrepareForRequest may still own the
	// gate when the provider rejects the request it raced. Failing here would
	// end the turn over a compaction that is about to fix the very overflow, so
	// wait for it (bounded by the caller) and reuse its result when it landed.
	before, versionBefore, _ := m.session.GetHistoryWithIdentity()
	var finish func()
	waited := false
	for {
		f, started := m.beginSummarization()
		if started {
			finish = f
			break
		}
		waited = true
		m.mu.Lock()
		done := m.summarizeDone
		m.mu.Unlock()
		if done == nil {
			runtime.Gosched()
			continue
		}
		select {
		case <-done:
			// finish() closes the channel just before releasing the gate.
			runtime.Gosched()
		case <-ctx.Done():
			return result, ctx.Err()
		}
	}
	defer finish()
	if waited {
		after, versionAfter, _ := m.session.GetHistoryWithIdentity()
		if versionAfter != versionBefore && len(after) < len(before) {
			result.Changed, result.Summarized = true, true
			result.Removed = len(before) - len(after)
			return result, nil
		}
	}
	ctx, cancel := m.compactionContext(ctx)
	defer cancel()
	ctx = context.WithValue(ctx, compactionRequestKey{}, struct{}{})
	_, _, sessionID := m.session.GetHistoryWithIdentity()
	run, err := m.beginCompactionHooks(ctx, sessionID)
	if err != nil {
		return result, err
	}
	defer run.close()
	ctx = run.ctx
	history, version, currentID := m.session.GetHistoryWithIdentity()
	if currentID != sessionID {
		return result, ErrCompactionSessionChanged
	}
	if m.summarizer != nil {
		committed, err := m.optimizeContext(ctx, run, &version)
		if err == nil {
			result.Changed, result.Summarized = committed, committed
			if committed {
				result.Removed = max(0, len(history)-len(m.session.GetHistory()))
			}
			return result, nil
		}
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		var generation *summaryGenerationError
		if !errors.As(err, &generation) && !errors.Is(err, ErrHistoryTooShort) && !errors.Is(err, ErrNothingToSummarize) && !errors.Is(err, errCompactionNoReduction) {
			return result, err
		}
	}
	// Never fall back over a turn or conversation changed during the failed
	// model round. In particular, don't summarize one session and truncate another.
	_, currentVersion, currentID := m.session.GetHistoryWithIdentity()
	if currentID != sessionID {
		return result, ErrCompactionSessionChanged
	}
	if currentVersion != version {
		return result, nil
	}
	result.Removed, err = m.emergencyTruncate(ctx, run, &version)
	result.Changed = result.Removed > 0
	return result, err
}
