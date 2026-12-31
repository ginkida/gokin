package ui

import (
	"strings"

	tea "github.com/charmbracelet/bubbletea"
)

// Model IDs contain digits, dots and slashes. While the filter owns text
// input those characters must never activate a numbered shortcut or switch.
type modelFilter struct {
	active  bool
	query   string
	results []ModelInfo
}

func (m Model) selectorModels() []ModelInfo {
	if m.modelFilter.active {
		return m.modelFilter.results
	}
	return m.selectorCatalog()
}

func (m *Model) refreshModelFilter(keepID string) {
	if !m.modelFilter.active {
		return
	}
	terms := strings.Fields(strings.ToLower(m.modelFilter.query))
	m.modelSelectedIndex = 0
	var matches []ModelInfo
next:
	for _, item := range m.selectorCatalog() {
		text := strings.ToLower(item.Name + " " + item.ID)
		for _, term := range terms {
			if !strings.Contains(text, term) {
				continue next
			}
		}
		if keepID != "" && item.ID == keepID {
			m.modelSelectedIndex = len(matches)
		}
		matches = append(matches, item)
	}
	m.modelFilter.results = matches
}

func (m *Model) handleModelFilterKeys(msg tea.KeyMsg) bool {
	if !m.modelFilter.active {
		if msg.String() != "/" || msg.Paste || !m.modelSelectorPrimaryActionReadable() {
			return false
		}
		selected, _ := m.selectedModelChoice()
		m.modelFilter.active = true
		m.refreshModelFilter(selected.ID)
		return true
	}
	switch msg.Type {
	case tea.KeyEsc:
		selected, _ := m.selectedModelChoice()
		m.modelFilter = modelFilter{}
		m.modelSelectedIndex = 0
		for i, item := range m.selectorCatalog() {
			if item.ID == selected.ID || (selected.ID == "" && m.isCurrentModel(item.ID)) {
				m.modelSelectedIndex = i
				break
			}
		}
		return true
	case tea.KeyCtrlU:
		m.modelFilter.query = ""
	case tea.KeyBackspace, tea.KeyCtrlH:
		m.modelFilter.query = removeLastGrapheme(m.modelFilter.query)
	case tea.KeyRunes, tea.KeySpace:
		if msg.Alt {
			return true
		}
		text := sanitizeHistorySearchText(string(msg.Runes))
		if msg.Type == tea.KeySpace {
			text = " "
		}
		if len(m.modelFilter.query)+len(text) > 256 {
			return true
		}
		m.modelFilter.query += text
	default:
		return false
	}
	m.refreshModelFilter("")
	return true
}

func (m Model) modelPickerNotice() string {
	if notice := safeKeyEntryText(m.modelSelectorNotice); notice != "" {
		return notice
	}
	if m.preview.needsKey {
		return "Setup required · enter a key after confirmation"
	}
	return ""
}
