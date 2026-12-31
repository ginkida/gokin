package ui

import (
	"slices"
	"strings"

	"gokin/internal/config"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

// Catalog previews never replace the live catalog or change the provider.
// In particular, Ollama can have a tag with the same ID as a hosted model.
type providerPreview struct {
	provider   string
	models     []ModelInfo
	needsKey   bool
	confirming bool
}

func providerShortName(provider string) string {
	if def := config.GetProvider(provider); def != nil {
		name, _, _ := strings.Cut(def.DisplayName, " (")
		return name
	}
	return safeKeyEntryText(provider)
}

func (m Model) selectorProvider() string {
	if m.preview.provider != "" {
		return m.preview.provider
	}
	return m.modelProvider
}

func (m Model) selectorCatalog() []ModelInfo {
	if m.preview.provider != "" {
		return m.preview.models
	}
	return m.availableModels
}

func (m Model) isCurrentModel(id string) bool {
	return m.preview.provider == "" && id != "" && id == safeKeyEntryText(m.currentModel)
}

func (m *Model) selectCurrentModelRow() {
	m.modelSelectedIndex = 0
	for i, model := range m.availableModels {
		if model.ID == m.currentModel {
			m.modelSelectedIndex = i
			break
		}
	}
}

func (m *Model) changeProviderTab(step int) {
	names := config.ProviderNames()
	index := slices.Index(names, m.selectorProvider())
	if index < 0 {
		return
	}
	next := names[(index+step+len(names))%len(names)]
	m.modelListRequestID = ""
	m.modelSelectorNotice = ""
	m.modelSelectedIndex = 0
	m.preview = providerPreview{}
	if next == m.modelProvider {
		m.selectCurrentModelRow()
		m.refreshModelFilter(m.currentModel)
		m.requestOllamaModels()
		return
	}
	m.preview.provider = next
	// Inactive Ollama stays offline until the user asks to load installed tags.
	// Never suggest a default tag that may not be installed.
	if next != "ollama" {
		m.preview.models = hostedModelChoices(next)
		m.preview.needsKey = m.providerConfigured != nil && !m.providerConfigured(next)
	}
	m.refreshModelFilter("")
	switch {
	case m.modelSwitchPending != "":
		m.modelSelectorNotice = "A model switch is still applying"
	case m.modelSelectorReturnState == StateSettings:
		m.modelSelectorNotice = "Open /model from chat to switch providers"
	case m.modelSelectorReturnState != StateInput || m.progressActive:
		m.modelSelectorNotice = "Finish the current turn to switch providers"
	}
}

func (m Model) providerTabHeader(width int) string {
	title := lipgloss.NewStyle().Bold(true).Foreground(ColorPrimary)
	muted := lipgloss.NewStyle().Foreground(ColorDim)
	provider := m.selectorProvider()
	header := title.Render("Select Model")
	if config.GetProvider(provider) == nil {
		return header + "  " + muted.Italic(true).Render(m.keyLabel("Ctrl+K"))
	}
	var tabs []string
	for _, name := range config.ProviderNames() {
		label := providerShortName(name)
		if name == provider {
			tabs = append(tabs, title.Render("["+label+"]"))
		} else {
			tabs = append(tabs, muted.Render(label))
		}
	}
	hint := muted.Render("Tab providers · / filter")
	if provider == "ollama" && m.onOllamaList != nil {
		hint = muted.Render("Tab · / filter · r Refresh")
	}
	if m.modelFilter.active {
		hint = muted.Render("Tab providers")
	}
	full := strings.Join(tabs, "  ")
	short := title.Render(providerShortName(provider))
	for _, row := range []string{header + "   " + full + "   " + hint, full + "  " + hint,
		header + "  " + short + "  " + hint, short + "  " + hint,
		short + "  " + muted.Render("Tab · /"), short + "  " + muted.Render("Tab")} {
		if lipgloss.Width(row) <= width {
			return row
		}
	}
	return short
}

func (m Model) canSwitchProvider() bool {
	return m.modelSelectorReturnState == StateInput && !m.progressActive &&
		m.modelSwitchPending == "" && m.keyEntryPendingProvider == "" && m.onSubmit != nil
}

func (m Model) providerConfirmationReadable() bool {
	return m.width >= 54 && m.height >= 12
}

func (m Model) renderProviderConfirmation() string {
	width, bordered := promptPaletteWidth(m.width)
	if !m.providerConfirmationReadable() {
		return resizeRecoveryLabel(max(1, width-4), "Esc Back")
	}
	title := lipgloss.NewStyle().Foreground(ColorPrimary).Bold(true)
	warn := lipgloss.NewStyle().Foreground(ColorWarning).Bold(true)
	selected, _ := m.selectedModelChoice()
	heading := "Switch provider"
	action := "y Switch and clear"
	if m.preview.needsKey {
		heading = "Set up provider"
		action = "y Enter key"
	}
	lines := []string{
		title.Render(heading),
		"",
		providerShortName(m.modelProvider) + " → " + providerShortName(m.preview.provider),
		m.styles.ModalSelected.Render(selected.ID),
		"",
		warn.Render("Switching clears the current conversation."),
		"",
		title.Render(action) + "  ·  Esc Back",
	}
	return wrapPromptContainer(strings.Join(lines, "\n"), width, bordered, ColorWarning)
}

func (m *Model) handleProviderConfirmation(msg tea.KeyMsg) tea.Cmd {
	switch msg.String() {
	case "esc", "q", "n":
		m.preview.confirming = false
	case "y":
		if msg.Paste || !m.providerConfirmationReadable() {
			return nil
		}
		if !m.canSwitchProvider() {
			m.preview.confirming = false
			m.modelSelectorNotice = "Wait for the current operation to finish"
			return nil
		}
		selected, ok := m.selectedModelChoice()
		p := config.GetProvider(m.preview.provider)
		if !ok || selected.ID == "" || p == nil {
			return nil
		}
		setup := m.preview.needsKey
		m.closeModelSelector()
		if setup {
			return m.openKeyEntry(OpenKeyEntryMsg{
				Provider: p.Name, DisplayName: p.DisplayName, SetupURL: p.SetupKeyURL, ModelID: selected.ID,
			})
		}
		if p.Name == "ollama" {
			return m.submitPaletteLine("/provider ollama " + selected.ID)
		}
		return m.submitPaletteLine("/model " + selected.ID)
	}
	return nil
}
