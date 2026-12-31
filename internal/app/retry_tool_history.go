package app

import (
	"context"
	"fmt"
	"strings"

	appcontext "gokin/internal/context"
	"google.golang.org/genai"
)

// setRetainedToolHistory commits progress before acknowledging its exact tool
// outcomes. Older turns cannot acknowledge this request's checkpoints, even if
// a provider reused a call ID. If cleaning changed the old prefix, retain the
// conservative replay guard rather than guessing where the new history starts.
func (a *App) setRetainedToolHistory(before, retained []*genai.Content) {
	retained = a.session.SetHistoryWithSkillCarry(retained, 0)
	if a.executor == nil || len(retained) <= len(before) {
		return
	}
	for idx, message := range before {
		if retained[idx] != message {
			return
		}
	}
	a.executor.AcknowledgeToolResults(retained[len(before):])
}

// recoverInterruptedContext makes completed tool work visible to the
// compactor. A failed first send contributes only the user's own message,
// which the retry will supply again. Leave that case entirely untouched.
func (a *App) recoverInterruptedContext(
	ctx context.Context, turn conversationLineage, before, attempt []*genai.Content, hard bool,
) (appcontext.ContextRecoveryResult, []*genai.Content, error) {
	var progress []*genai.Content
	if len(attempt) > len(before) {
		delta := stripOrphanFunctionCalls(attempt[len(before):])
		if lastModelToolContext(delta) != "" || lastModelText(delta) != "" {
			progress = delta
		}
	}
	if len(progress) > 0 {
		// A background compaction may have replaced the prefix while the
		// model was streaming. Append only this attempt to the latest window.
		current, version, id := a.session.GetHistoryWithIdentity()
		if id != turn.sessionID || a.recoveryEpoch.Load() != turn.epoch ||
			!a.session.SetHistoryIfVersion(append(current, progress...), version) {
			return appcontext.ContextRecoveryResult{}, nil, appcontext.ErrCompactionSessionChanged
		}
		a.syncToolCheckpoints()
	}
	if a.executor != nil {
		a.executor.SetSideEffectDedup(true)
	}
	var recovery appcontext.ContextRecoveryResult
	var err error
	if hard {
		recovery, err = a.contextManager.RecoverByTruncation(ctx)
	} else {
		recovery, err = a.contextManager.RecoverFromContextLimit(ctx)
	}
	if len(progress) > 0 && a.conversationLineageMatches(turn) {
		// Retire only results still visible verbatim after compaction.
		// Dropped or summarized effects need their replay guard on retry.
		if a.executor != nil {
			fresh := make(map[*genai.Content]bool, len(progress))
			for _, msg := range progress {
				fresh[msg] = true
			}
			var retained []*genai.Content
			for _, msg := range a.session.GetHistory() {
				if fresh[msg] {
					retained = append(retained, msg)
				}
			}
			a.executor.AcknowledgeToolResults(retained)
			a.syncToolCheckpoints()
		}
		if a.sessionManager != nil {
			_ = a.sessionManager.SaveAfterMessage()
		}
	}
	return recovery, progress, err
}

// Repeating a shorter prompt is harmless and keeps it next to the retry note.
const retainedPromptMinRunes = 1000

// referRetainedPrompt replaces the prompt inside a retry message with a
// pointer to it, but only when history still holds the prompt word for word.
// A summarized, shortened or dropped prompt is sent again in full.
func referRetainedPrompt(retryMessage, prompt string, history []*genai.Content) (string, bool) {
	prompt = strings.TrimSpace(prompt)
	runes := []rune(prompt)
	if len(runes) < retainedPromptMinRunes || !strings.Contains(retryMessage, prompt) {
		return retryMessage, false
	}
	for _, message := range history {
		if message == nil || message.Role != genai.RoleUser {
			continue
		}
		for _, part := range message.Parts {
			if part != nil && strings.Contains(part.Text, prompt) {
				note := fmt.Sprintf("[System note: the user's current request is kept in full earlier in this conversation, in the message containing %q. Carry out that whole request.]",
					string(runes[:200]))
				return strings.Replace(retryMessage, prompt, note, 1), true
			}
		}
	}
	return retryMessage, false
}
