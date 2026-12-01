package ui

import (
	tea "github.com/charmbracelet/bubbletea"
	"testing"
)

func TestDeferredMCPQuestionWaitsForVisibleQuestionAndKeepsOwnAnswer(t *testing.T) {
	m := newPromptCorrelationModel()
	answers := map[string]string{}
	m.SetQuestionCallbackWithID(func(id, answer string) { answers[id] = answer })
	m = updatePromptCorrelationModel(t, m, QuestionRequestMsg{ID: "foreground", Question: "Existing question", Options: []string{"first"}})
	m = updatePromptCorrelationModel(t, m, QuestionRequestMsg{ID: "mcp-A", Question: "Task A", Options: []string{"answer-A"}, DeferIfBusy: true})
	m = updatePromptCorrelationModel(t, m, QuestionRequestMsg{ID: "mcp-B", Question: "Task B", Options: []string{"answer-B"}, DeferIfBusy: true})
	if len(answers) != 0 || m.questionRequest.ID != "foreground" || len(m.deferredQuestions) != 2 {
		t.Fatalf("queued input clobbered/cancelled another question: %#v", answers)
	}
	for _, id := range []string{"foreground", "mcp-A", "mcp-B"} {
		if m.questionRequest == nil || m.questionRequest.ID != id {
			t.Fatalf("queue order lost at %s: %#v", id, m.questionRequest)
		}
		m = updatePromptCorrelationModel(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'1'}})
	}
	if answers["foreground"] != "first" || answers["mcp-A"] != "answer-A" || answers["mcp-B"] != "answer-B" {
		t.Fatalf("answers crossed prompt owners: %#v", answers)
	}
}

func TestDeferredMCPQuestionExpiresWithoutReappearing(t *testing.T) {
	m := newPromptCorrelationModel()
	m.SetQuestionCallbackWithID(func(string, string) {})
	m = updatePromptCorrelationModel(t, m, QuestionRequestMsg{ID: "front", Question: "Front", Options: []string{"ok"}})
	done := make(chan struct{})
	m = updatePromptCorrelationModel(t, m, QuestionRequestMsg{ID: "cancelled", Question: "Cancelled task", DeferIfBusy: true, Done: done})
	m = updatePromptCorrelationModel(t, m, QuestionRequestMsg{ID: "expired", Question: "Expired task", DeferIfBusy: true})
	close(done)
	m = updatePromptCorrelationModel(t, m, PromptExpiredMsg{Kind: PromptKindQuestion, ID: "expired"})
	if m.questionRequest.ID != "front" || len(m.deferredQuestions) != 0 {
		t.Fatal("expiry removed the wrong prompt or retained stale queued input")
	}
	m = updatePromptCorrelationModel(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'1'}})
	if m.state == StateQuestionPrompt {
		t.Fatal("expired queued input reappeared")
	}
}
