package ui

import (
	"strings"

	"gokin/internal/config"
)

// OllamaModelsMsg belongs to one opening or refresh of the model selector.
type OllamaModelsMsg struct {
	RequestID string
	Tags      []string
	Failed    bool
}

func (m Model) awaitingOllamaCatalog() bool {
	return m.preview.provider == "ollama" && len(m.preview.models) == 0
}

func (m *Model) requestOllamaModels() {
	if m.state != StateModelSelector || m.selectorProvider() != "ollama" || m.preview.confirming ||
		m.onOllamaList == nil || m.modelSwitchPending != "" || m.modelListRequestID != "" {
		return
	}
	m.modelListRequestID = m.nextUIRequestID("ollama-list", &m.modelListRequestSeq)
	m.modelSelectorNotice = "Loading installed models…"
	m.onOllamaList(m.modelListRequestID)
}

func (m *Model) receiveOllamaModels(msg OllamaModelsMsg) {
	if m.state != StateModelSelector || m.selectorProvider() != "ollama" || m.preview.confirming ||
		msg.RequestID == "" || msg.RequestID != m.modelListRequestID {
		return
	}
	m.modelListRequestID = ""
	selected, _ := m.selectedModelChoice()
	if m.preview.provider == "ollama" {
		m.receiveOllamaPreview(msg, selected.ID)
		return
	}
	// Pin the configured model to the first row even when it isn't installed.
	// A late response must never change what pressing 1 would select.
	current := m.currentModel
	models := []ModelInfo{{ID: current, Name: current, Description: "Configured · not listed by Ollama"}}
	m.modelSelectorNotice = ""
	m.modelSelectedIndex = 0
	switch {
	case msg.Failed:
		models[0].Description = "Check the Ollama server or use /model <tag>."
		m.modelSelectorNotice = "Ollama unavailable · r Retry"
	case len(msg.Tags) == 0:
		models[0].Description = "Install a model with ollama pull <tag>."
		m.modelSelectorNotice = "No installed models · r Refresh"
	default:
		for _, tag := range msg.Tags {
			if tag == "" || safeKeyEntryText(tag) != tag {
				continue
			}
			if tag == current || tag == current+":latest" {
				models[0].Description = "Installed on Ollama"
				continue
			}
			if tag == selected.ID {
				m.modelSelectedIndex = len(models)
			}
			models = append(models, ModelInfo{ID: tag, Name: tag, Description: "Installed on Ollama"})
		}
	}
	m.SetAvailableModels(models)
	m.refreshModelFilter(selected.ID)
}

// A preview has no configured row. Only offer concrete installed tags, and
// never use a tag from a failed refresh to initiate a provider switch.
func (m *Model) receiveOllamaPreview(msg OllamaModelsMsg, keepID string) {
	m.preview.models = nil
	m.modelSelectedIndex = 0
	m.modelSelectorNotice = ""
	if !msg.Failed {
		for _, tag := range msg.Tags {
			// A leading quote starts a quoted argument in the slash parser.
			if config.ValidateModelSelection("ollama", "", tag) != nil ||
				strings.HasPrefix(tag, "'") || strings.HasPrefix(tag, "\"") || safeKeyEntryText(tag) != tag {
				continue
			}
			if tag == keepID {
				m.modelSelectedIndex = len(m.preview.models)
			}
			m.preview.models = append(m.preview.models, ModelInfo{ID: tag, Name: tag, Description: "Installed on Ollama"})
		}
	}
	switch {
	case msg.Failed:
		m.modelSelectorNotice = "Ollama unavailable · check the server and retry"
	case len(m.preview.models) == 0:
		m.modelSelectorNotice = "No installed models · run ollama pull <tag>"
	}
	m.refreshModelFilter(keepID)
}
