package app

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"unicode"

	"gokin/internal/chat"
)

func decodeSDKSessionTitle(raw json.RawMessage) (string, error) {
	var title string
	if json.Unmarshal(raw, &title) != nil || strings.TrimSpace(title) == "" {
		return "", fmt.Errorf("session title must be a nonempty string")
	}
	if strings.ContainsFunc(title, func(r rune) bool { return unicode.IsControl(r) && !unicode.IsSpace(r) }) {
		return "", fmt.Errorf("session title contains a control character")
	}
	return title, nil
}

func (a *App) renameSDKSession(ctx context.Context, data json.RawMessage) (map[string]any, error) {
	var request struct {
		Title     json.RawMessage `json:"title"`
		Source    string          `json:"source"`
		SessionID *string         `json:"session_id"`
	}
	if err := json.Unmarshal(data, &request); err != nil {
		return nil, fmt.Errorf("invalid rename_session request: %w", err)
	}
	title, err := decodeSDKSessionTitle(request.Title)
	if err != nil {
		return nil, err
	}
	if request.Source != "" && request.Source != "host" && request.Source != "remote" {
		return nil, fmt.Errorf("unknown session title source %q", request.Source)
	}
	var target string
	if request.SessionID != nil {
		target = *request.SessionID
		if err := chat.ValidateSessionID(target); err != nil {
			return nil, err
		}
	}
	if err := a.setSDKSessionTitle(ctx, title, target, false); err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

func (a *App) setSDKSessionTitle(ctx context.Context, title, target string, initial bool) error {
	if err := a.lockSDKSessionLease(ctx); err != nil {
		return err
	}
	defer a.sessionLeaseMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	a.mu.Lock()
	closed := a.shuttingDown
	a.mu.Unlock()
	if a.session == nil || closed {
		return fmt.Errorf("session title requires an active session")
	}
	id := a.session.GetID()
	if target != "" && target != id {
		return fmt.Errorf("rename target %q is no longer the active session", target)
	}
	before := a.session.GetTitle()
	if initial {
		a.sessionStartMu.Lock()
		source := a.sessionStartSource
		a.sessionStartMu.Unlock()
		if source != "" && source != "startup" || before != "" || a.session.MessageCount() != 0 {
			return nil
		}
	}
	if !a.sessionManager.PersistenceEnabled() {
		a.session.SetTitle(title)
		return nil
	}
	if a.sessionLease == nil {
		lease, err := chat.AcquireSessionWriterLease(id)
		if err != nil {
			return err
		}
		a.sessionLease = lease
	}
	if !a.sessionLease.IsActive() || a.sessionLease.SessionID() != id {
		return fmt.Errorf("session title update requires the active session writer lease")
	}
	return a.sessionManager.ApplyAndSave(func() (func(), error) {
		a.session.SetTitle(title)
		return func() { a.session.SetTitle(before) }, nil
	})
}
