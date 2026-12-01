package app

import (
	"strings"
	"testing"
	"time"

	"gokin/internal/chat"
	"gokin/internal/ui"
)

func TestMCPConsentInstructionsStayOutsideModelSession(t *testing.T) {
	program, model := newCapturingProgram(t)
	app := &App{program: program, session: chat.NewSession()}
	const authorizationURL = "https://example.com/authorize?state=test-state&code_challenge=public-proof"
	if err := app.ShowMCPAuthorizationURL(authorizationURL, "http://localhost:8765/callback"); err != nil {
		t.Fatal(err)
	}
	deadline := time.After(time.Second)
	for {
		model.mu.Lock()
		found := false
		for _, message := range model.msgs {
			if text, ok := message.(ui.StreamTextMsg); ok && strings.Contains(string(text), authorizationURL) {
				found = true
			}
		}
		model.mu.Unlock()
		if found {
			break
		}
		select {
		case <-deadline:
			t.Fatal("OAuth instructions never reached the terminal")
		case <-time.After(time.Millisecond):
		}
	}
	if app.session.MessageCount() != 0 {
		t.Fatal("OAuth instructions entered the model session")
	}
	if err := (&App{}).ShowMCPAuthorizationURL(authorizationURL, "http://localhost:8765/callback"); err == nil {
		t.Fatal("headless auth URL was silently discarded")
	}
}
