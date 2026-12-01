package ui

import tea "github.com/charmbracelet/bubbletea"

func questionExpired(question QuestionRequestMsg) bool {
	select {
	case <-question.Done:
		return true
	default:
		return false
	}
}

func (m Model) updateWithDeferredQuestions(msg tea.Msg) (tea.Model, tea.Cmd) {
	// A cancelled waiter must never reappear after another modal closes.
	var queue []QuestionRequestMsg
	expired, hasExpiry := msg.(PromptExpiredMsg)
	for _, question := range m.deferredQuestions {
		if questionExpired(question) || hasExpiry && expired.Kind == PromptKindQuestion && expired.ID == question.ID {
			continue
		}
		queue = append(queue, question)
	}
	m.deferredQuestions = queue
	updated, command := m.update(msg)
	next, ok := updated.(Model)
	if !ok || next.isModalState() {
		return updated, command
	}
	for len(next.deferredQuestions) > 0 {
		question := next.deferredQuestions[0]
		next.deferredQuestions = append([]QuestionRequestMsg(nil), next.deferredQuestions[1:]...)
		if questionExpired(question) {
			continue
		}
		shown, show := next.update(question)
		return shown, tea.Batch(command, show)
	}
	return next, command
}
