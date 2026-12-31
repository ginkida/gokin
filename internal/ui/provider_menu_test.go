package ui

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

func TestModelSelectorHostedIDsFitWithoutSplitting(t *testing.T) {
	m := NewModel()
	m.width, m.height = 90, 34
	m.SetProviderModels("kimi", "k3.2-flash")
	m.SetCurrentModel("k3.2-flash")
	m.openModelSelector()
	view := stripAnsi(m.renderModelSelector())
	for _, want := range []string{"Current: Kimi K3.2 Flash", "k3.2-flash", "k3.1-pro-highspeed", "Plus up to 256K"} {
		if !strings.Contains(view, want) {
			t.Errorf("picker missing %q:\n%s", want, view)
		}
	}
	for _, width := range []int{20, 36, 48, 62, 80} {
		m.width = width
		view = stripAnsi(m.renderModelSelector())
		for _, line := range strings.Split(view, "\n") {
			if lipgloss.Width(line) > width || strings.Contains(line, "k3.1-pro-") &&
				!strings.Contains(line, "k3.1-pro-highspeed") {
				t.Errorf("width=%d clipped a row or model ID: %q", width, line)
			}
		}
	}
}

func TestOllamaPickerLoadsRefreshesAndSelectsInstalledTags(t *testing.T) {
	m := NewModel()
	m.SetCurrentModel("qwen3")
	m.SetProviderModels("ollama", "qwen3")
	var requests []string
	var switched []string
	m.SetModelPickerCallbacks(func(id string) { requests = append(requests, id) }, func(id, provider, model string) {
		switched = append(switched, id, provider, model)
	})
	m.openModelSelector()
	refresh := tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'r'}}
	_ = m.handleModelSelectorKeys(refresh)
	if len(requests) != 1 || requests[0] == "" || !strings.Contains(m.renderModelSelector(), "Refresh") {
		t.Fatalf("unexpected requests %q or missing refresh action", requests)
	}
	m.closeModelSelector()
	m.openModelSelector()
	if len(requests) != 2 || requests[1] == requests[0] {
		t.Fatalf("menu lifetime not respected: %q", requests)
	}
	_ = m.handleMessageTypes(OllamaModelsMsg{RequestID: requests[0], Tags: []string{"stale"}})
	if len(m.availableModels) != 1 || m.modelListRequestID != requests[1] {
		t.Fatalf("late response replaced newer request: %+v", m.availableModels)
	}
	_ = m.handleMessageTypes(OllamaModelsMsg{RequestID: requests[1],
		Tags: []string{"k3.1-pro", "qwen3:latest", "tag\nline"}})
	if len(m.availableModels) != 2 || m.availableModels[0].ID != "qwen3" || m.availableModels[1].ID != "k3.1-pro" {
		t.Fatalf("unexpected models: %+v", m.availableModels)
	}
	m.modelSelectedIndex = 1
	_ = m.handleModelSelectorKeys(refresh)
	_ = m.handleMessageTypes(OllamaModelsMsg{RequestID: m.modelListRequestID,
		Tags: []string{"aa", "k3.1-pro", "qwen3:latest"}})
	if m.modelSelectedIndex != 2 {
		t.Errorf("refresh failed to preserve selected model: %v", m.modelSelectedIndex)
	}
	_ = m.selectModelAt(m.modelSelectedIndex)
	if len(switched) != 3 || switched[0] == "" || switched[1] != "ollama" || switched[2] != "k3.1-pro" ||
		m.currentModel != "qwen3" {
		t.Fatalf("switch not pending for the correct provider: %v current=%s", switched, m.currentModel)
	}
}

func TestOllamaPickerFailuresAndProviderChange(t *testing.T) {
	m := NewModel()
	m.SetModelPickerCallbacks(func(string) {}, nil)
	_ = m.handleMessageTypes(ConfigUpdateMsg{Revision: 1, ModelProvider: "ollama", ModelName: "coder"})
	m.openModelSelector()
	m.receiveOllamaModels(OllamaModelsMsg{RequestID: m.modelListRequestID, Failed: true})
	if len(m.availableModels) != 1 || !strings.Contains(m.modelSelectorNotice, "Retry") {
		t.Fatalf("failed discovery: %q, %+v", m.modelSelectorNotice, m.availableModels)
	}
	m.requestOllamaModels()
	m.receiveOllamaModels(OllamaModelsMsg{RequestID: m.modelListRequestID})
	if !strings.Contains(m.modelSelectorNotice, "No installed") ||
		!strings.Contains(m.availableModels[0].Description, "ollama pull") {
		t.Fatalf("missing install help: %q, %+v", m.modelSelectorNotice, m.availableModels)
	}
	m.requestOllamaModels()
	id := m.modelListRequestID
	_ = m.handleMessageTypes(ConfigUpdateMsg{Revision: 2, ModelProvider: "kimi", ModelName: "k3.1-pro"})
	m.receiveOllamaModels(OllamaModelsMsg{RequestID: id, Tags: []string{"stale"}})
	if m.modelListRequestID != "" || m.modelSelectorNotice != "" ||
		m.modelProvider != "kimi" || m.availableModels[0].ID == "stale" {
		t.Fatalf("Ollama replaced hosted catalog: %+v", m.availableModels)
	}
}

func TestLocalModelIdentityDoesNotSuggestHostedFailover(t *testing.T) {
	m := NewModel()
	m.runtimeStatus.Provider = "ollama"
	for _, tag := range []string{"k3.1-pro", "glm-5.4", "deepseek-flash", "local-preview:latest"} {
		m.SetProviderModels("ollama", tag)
		m.SetCurrentModel(tag)
		for _, label := range []string{m.compactIdentity(50), stripAnsi(m.identitySegment())} {
			if label != "ollama/"+tag {
				t.Errorf("wrong local identity %q for %q", label, tag)
			}
		}
	}
}

func TestProviderUpdatesReplaceModelPicker(t *testing.T) {
	m := NewModel()
	m.SetProviderModels("glm", "glm-5.3-flash")
	_ = m.handleMessageTypes(ConfigUpdateMsg{Revision: 3, ModelProvider: "kimi", ModelName: "k3.1-pro"})
	_ = m.handleMessageTypes(ConfigUpdateMsg{Revision: 2, ModelProvider: "glm", ModelName: "glm-5.4"})
	var ids []string
	for _, model := range m.availableModels {
		ids = append(ids, model.ID)
	}
	if m.currentModel != "k3.1-pro" || !slices.Contains(ids, "k3.1-pro-highspeed") || !slices.Contains(ids, "k3.2-flash") || slices.Contains(ids, "glm-5.4") {
		t.Fatalf("stale picker %s: %v", m.currentModel, ids)
	}
	m.runtimeStatus.Provider = "kimi"
	if got := m.compactIdentity(40); !strings.Contains(got, "k3.1-pro") || strings.Contains(got, "→") {
		t.Errorf("Kimi incorrectly marked as failover: %s", got)
	}
	for _, id := range []string{"k3.1-pro", "k3.2-flash", "glm-5.4", "deepseek-flash"} {
		if !slices.Contains(defaultModelNames(), id) {
			t.Errorf("missing completion for %s", id)
		}
	}
	_ = m.handleMessageTypes(ConfigUpdateMsg{Revision: 4, ModelProvider: "ollama", ModelName: "kimi-k2:latest"})
	if len(m.availableModels) != 1 || m.availableModels[0].ID != "kimi-k2:latest" {
		t.Fatalf("local tags: %v", m.availableModels)
	}
}

func TestProviderTabSelectionRequiresVisibleConfirmationAndPreservesDraft(t *testing.T) {
	m := NewModel()
	m.width, m.height = 80, 24
	m.SetCurrentModel("k3.1-pro")
	m.SetProviderModels("ollama", "k3.1-pro") // A local tag may match a hosted ID.
	var requests, submissions []string
	m.SetModelPickerCallbacks(func(id string) { requests = append(requests, id) }, func(_, _, _ string) {
		t.Fatal("cross-provider pick used the active-provider callback")
	})
	m.SetCallbacks(func(line string) { submissions = append(submissions, line) }, nil)
	m.input.textarea.SetValue("draft before opening /model")
	m.openModelSelector()
	m.handleKeyMsg(tea.KeyMsg{Type: tea.KeyShiftTab})
	m.receiveOllamaModels(OllamaModelsMsg{RequestID: requests[0], Tags: []string{"late"}})
	view := stripAnsi(m.renderModelSelector())
	if m.modelProvider != "ollama" || !strings.Contains(view, "[Kimi Code]") ||
		strings.Contains(view, "(current)") || strings.Contains(view, "late") {
		t.Fatalf("tab mutated active selection or accepted stale discovery:\n%s", view)
	}
	m.handleKeyMsg(tea.KeyMsg{Type: tea.KeyRight})
	if len(requests) != 2 || m.preview.provider != "" {
		t.Fatal("returning to active Ollama did not refresh it")
	}
	m.handleKeyMsg(tea.KeyMsg{Type: tea.KeyLeft})
	quickPick := tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("2")}
	yes := tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("y")}
	m.handleKeyMsg(quickPick)
	m.handleKeyMsg(tea.KeyMsg{Type: tea.KeyEnter})
	m.handleKeyMsg(tea.KeyMsg{Type: tea.KeyRunes, Runes: yes.Runes, Paste: true})
	if view := stripAnsi(m.renderModelSelector()); !strings.Contains(view, "k3.1-pro") ||
		!strings.Contains(view, "clears the current conversation") || len(submissions) != 0 {
		t.Fatalf("unsafe confirmation: %v\n%s", submissions, view)
	}
	m.handleKeyMsg(tea.KeyMsg{Type: tea.KeyEsc})
	if m.preview.confirming || m.selectorProvider() != "kimi" {
		t.Fatal("escape should return to the selected model and tab")
	}
	m.handleKeyMsg(tea.KeyMsg{Type: tea.KeyEnter})
	m.height = 6
	m.handleKeyMsg(yes)
	if !strings.Contains(m.renderModelSelector(), "Resize") || len(submissions) != 0 {
		t.Fatal("accepted hidden warning after resize")
	}
	m.width, m.height = 54, 12
	if view := stripAnsi(m.renderModelSelector()); lipgloss.Width(view) > m.width ||
		lipgloss.Height(view) >= m.height || !strings.Contains(view, "y Switch and clear") {
		t.Fatalf("warning does not fit:\n%s", view)
	}
	m.handleKeyMsg(yes)
	if !slices.Equal(submissions, []string{"/model k3.1-pro"}) || m.state != StateProcessing ||
		m.input.Value() != "draft before opening /model" {
		t.Fatalf("wrong switch or lost draft: %q, state=%v, draft=%q", submissions, m.state, m.input.Value())
	}
}

func TestProviderTabPreviewIsOfflineAndChecksForAnActiveTurn(t *testing.T) {
	m := NewModel()
	m.width, m.height = 90, 30
	m.SetCurrentModel("k3.1-pro")
	m.SetProviderModels("kimi", "k3.1-pro")
	var requests []string
	m.SetModelPickerCallbacks(func(id string) { requests = append(requests, id) }, nil)
	var line string
	m.SetCallbacks(func(s string) { line = s }, nil)
	m.openModelSelector()
	for _, provider := range []string{"ollama", "glm", "deepseek", "kimi", "ollama"} {
		m.handleKeyMsg(tea.KeyMsg{Type: tea.KeyTab})
		if m.selectorProvider() != provider || len(m.selectorModels()) == 0 && provider != "ollama" {
			t.Fatalf("bad tab for %s: %s", provider, m.selectorProvider())
		}
	}
	if len(requests) != 0 || !strings.Contains(m.renderModelSelector(), "Load installed") {
		t.Fatal("browsing must not probe an inactive Ollama server")
	}
	enter := tea.KeyMsg{Type: tea.KeyEnter}
	m.handleKeyMsg(enter)
	m.handleKeyMsg(enter)
	if len(requests) != 1 || m.preview.confirming {
		t.Fatal("explicit preview should request tags once, without initiating a switch")
	}
	m.receiveOllamaModels(OllamaModelsMsg{RequestID: requests[0], Tags: []string{"k3.1-pro", "team/local:32b"}})
	if len(m.selectorModels()) != 2 || m.isCurrentModel("k3.1-pro") || m.modelProvider != "kimi" {
		t.Fatal("Ollama preview leaked into the active provider")
	}
	m.handleKeyMsg(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("r")})
	m.handleKeyMsg(enter)
	m.receiveOllamaModels(OllamaModelsMsg{RequestID: requests[1], Tags: []string{"late"}})
	if !m.preview.confirming || !strings.Contains(m.renderModelSelector(), "k3.1-pro") {
		t.Fatal("pending refresh changed the tag during confirmation")
	}
	m.modelSelectorReturnState = StateStreaming
	yes := tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("y")}
	m.handleKeyMsg(yes)
	if line != "" || m.state != StateModelSelector || m.preview.confirming {
		t.Fatal("switched during a turn")
	}
	m.modelSelectorReturnState = StateInput
	m.handleKeyMsg(tea.KeyMsg{Type: tea.KeyEnter})
	m.handleKeyMsg(yes)
	if line != "/provider ollama k3.1-pro" {
		t.Fatalf("wrong command: %q", line)
	}
}

func TestProviderPickerLoginCarriesExactModelAcrossEmptyRetry(t *testing.T) {
	m := NewModel()
	m.width, m.height = 90, 30
	m.SetCurrentModel("deepseek-v4-pro")
	m.SetProviderModels("deepseek", m.currentModel)
	m.SetCallbacks(func(string) { t.Fatal("login reached chat") }, nil)
	var request, target string
	m.SetProviderLoginCallbacks(func(string) bool { return false }, func(key string) error {
		if key == "short" {
			return fmt.Errorf("too short")
		}
		return nil
	}, func(id, provider, key, model string) {
		request, target = id, provider+"/"+model
	})
	m.openModelSelector()
	m.handleKeyMsg(tea.KeyMsg{Type: tea.KeyTab})
	m.handleKeyMsg(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("2")})
	m.handleKeyMsg(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("y")})
	if m.state != StateAPIKeyEntry || !strings.Contains(m.renderKeyEntry(), "k3.1-pro") {
		t.Fatal("target missing from masked setup")
	}
	m.keyEntryInput.SetValue("short")
	m.handleKeyEntryKeys(tea.KeyMsg{Type: tea.KeyEnter})
	if request != "" || m.state != StateAPIKeyEntry || m.keyEntryInput.Value() != "" ||
		strings.Count(stripAnsi(m.View()), "too short") != 1 || m.keyEntryModelID != "k3.1-pro" {
		t.Fatalf("invalid credential should be rejected once, in place:\n%s", stripAnsi(m.View()))
	}
	m.keyEntryInput.SetValue("synthetic-test-only")
	m.handleKeyEntryKeys(tea.KeyMsg{Type: tea.KeyEnter})
	if target != "kimi/k3.1-pro" || request == "" || len(m.input.history) > 0 {
		t.Fatalf("login lost model or touched history: target=%s", target)
	}
	m.handleMessageTypes(KeyEntryResultMsg{RequestID: request, Provider: "kimi", Message: "Retry"})
	if m.state != StateAPIKeyEntry || m.keyEntryModelID != "k3.1-pro" || m.keyEntryInput.Value() != "" {
		t.Fatal("retry must retain only the provider and model")
	}
	m.handleKeyEntryKeys(tea.KeyMsg{Type: tea.KeyEsc})
	if m.keyEntryModelID != "" || m.state != StateInput {
		t.Fatal("cancel retained a pending selection")
	}
}

func TestModelFilterRetainsQueryAcrossTabsAndConsumesNumericShortcuts(t *testing.T) {
	m := NewModel()
	m.applyResize(&tea.WindowSizeMsg{Width: 80, Height: 24})
	m.SetProviderModels("deepseek", "deepseek-v4-pro")
	m.SetCurrentModel("deepseek-v4-pro")
	var submitted string
	m.SetCallbacks(func(line string) { submitted = line }, nil)
	m.openModelSelector()
	typeKeys := func(s string) {
		for _, r := range s {
			m.handleKeyMsg(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
		}
	}
	typeKeys("/k3.1")
	m.handleKeyMsg(tea.KeyMsg{Type: tea.KeyEnter})
	if !strings.Contains(stripAnsi(m.View()), "No matching models") || submitted != "" {
		t.Fatal("an unmatched query submitted or selected a model")
	}
	m.handleKeyMsg(tea.KeyMsg{Type: tea.KeyTab})
	m.handleKeyMsg(tea.KeyMsg{Type: tea.KeySpace})
	typeKeys("HIGH")
	view := stripAnsi(m.View())
	if !strings.Contains(view, "Filter: k3.1 HIGH") || !strings.Contains(view, "k3.1-pro-highspeed") ||
		len(m.selectorModels()) != 1 || m.preview.confirming || strings.Contains(view, "1-2 Select") {
		t.Fatalf("bad filtered picker:\n%s", view)
	}
	m.handleKeyMsg(tea.KeyMsg{Type: tea.KeyEnter})
	m.handleKeyMsg(tea.KeyMsg{Type: tea.KeyEsc})
	if !m.modelFilter.active || m.preview.confirming {
		t.Fatal("Esc must return to the filtered results")
	}
	m.handleKeyMsg(tea.KeyMsg{Type: tea.KeyEsc})
	selected, _ := m.selectedModelChoice()
	if m.modelFilter.active || selected.ID != "k3.1-pro-highspeed" {
		t.Fatal("clearing filter lost selected model")
	}
	m.handleKeyMsg(tea.KeyMsg{Type: tea.KeyEnter})
	typeKeys("y")
	if submitted != "/model k3.1-pro-highspeed" {
		t.Fatalf("submitted %q", submitted)
	}
}

func TestOllamaDiscoveryRespectsFilterTypedWhileWaiting(t *testing.T) {
	m := NewModel()
	m.width, m.height = 84, 24
	m.SetProviderModels("ollama", "qwen3")
	m.SetCurrentModel("qwen3")
	var chosen string
	m.SetModelPickerCallbacks(func(string) {}, func(_, provider, id string) { chosen = provider + "/" + id })
	m.openModelSelector()
	m.handleKeyMsg(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("/")})
	m.handleKeyMsg(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("team/qwen:32b"), Paste: true})
	m.receiveOllamaModels(OllamaModelsMsg{RequestID: m.modelListRequestID,
		Tags: []string{"qwen3", "team/qwen:32b", "team/qwen:8b"}})
	if models := m.selectorModels(); len(models) != 1 || models[0].ID != "team/qwen:32b" {
		t.Fatalf("unexpected results: %+v", models)
	}
	m.handleKeyMsg(tea.KeyMsg{Type: tea.KeyEnter})
	if chosen != "ollama/team/qwen:32b" || m.modelFilter.active {
		t.Fatalf("wrong local model: %s", chosen)
	}
}

func TestInactiveOllamaKeepsFilterAndOffersRecoveryBeforeSwitch(t *testing.T) {
	m := NewModel()
	m.width, m.height = 80, 24
	m.SetCurrentModel("k3.1-pro")
	m.SetProviderModels("kimi", "k3.1-pro")
	m.SetModelPickerCallbacks(func(string) {}, nil)
	m.SetCallbacks(func(string) { t.Fatal("unexpected provider switch") }, nil)
	m.openModelSelector()
	for _, text := range []string{"/", "qwen"} {
		m.handleKeyMsg(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(text)})
	}
	m.handleKeyMsg(tea.KeyMsg{Type: tea.KeyTab})
	for _, fail := range []bool{true, false} {
		m.handleKeyMsg(tea.KeyMsg{Type: tea.KeyEnter})
		m.receiveOllamaModels(OllamaModelsMsg{RequestID: m.modelListRequestID, Failed: fail})
		view := stripAnsi(m.renderModelSelector())
		if !strings.Contains(view, "Load installed") || !strings.Contains(view, "qwen") ||
			fail && !strings.Contains(view, "unavailable") || !fail && !strings.Contains(view, "ollama pull") {
			t.Fatalf("missing retry or query:\n%s", view)
		}
	}
	m.handleKeyMsg(tea.KeyMsg{Type: tea.KeyEnter})
	m.receiveOllamaModels(OllamaModelsMsg{RequestID: m.modelListRequestID,
		Tags: []string{"other", "'qwen'", "qwen invalid", "team/qwen:14b"}})
	if len(m.selectorModels()) != 1 || m.selectorModels()[0].ID != "team/qwen:14b" {
		t.Fatalf("invalid filtered tags: %v", m.selectorModels())
	}
	m.handleKeyMsg(tea.KeyMsg{Type: tea.KeyEsc})
	m.handleKeyMsg(tea.KeyMsg{Type: tea.KeyEsc})
	if m.modelProvider != "kimi" || m.currentModel != "k3.1-pro" || m.state != StateInput {
		t.Fatal("lost active model after cancelling preview")
	}
}

func TestMaskedLoginHasOneVisibleConfirmation(t *testing.T) {
	m := NewModel()
	m.applyResize(&tea.WindowSizeMsg{Width: 90, Height: 26})
	m.SetKeyEntrySubmitCallback(func(string, string) {})
	m.openKeyEntry(OpenKeyEntryMsg{Provider: "kimi", ModelID: "k3.1-pro"})
	m.keyEntryInput.SetValue("synthetic-key-only")
	m.handleKeyEntryKeys(tea.KeyMsg{Type: tea.KeyEnter})
	const detail = "Kimi Code API key saved · k3.1-pro · session cleared"
	m.handleMessageTypes(KeyEntryResultMsg{Provider: "kimi", Success: true, Message: detail, Output: "✓ " + detail})
	view := stripAnsi(m.View())
	if strings.Count(view, detail) != 1 || m.toastManager.Count() != 0 || strings.Contains(view, "synthetic") {
		t.Fatalf("expected one confirmation without the key:\n%s", view)
	}
}
