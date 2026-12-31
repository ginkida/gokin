package ui

import (
	"os"
	"slices"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
)

func TestSubmittedHistorySurvivesValueCopiesAndConcurrentExits(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	seed := NewInputModel(DefaultStyles(), "")
	seed.SetHistory([]string{"older prompt"})
	if err := seed.SaveHistory(); err != nil {
		t.Fatal(err)
	}
	terminals := []*Model{NewModel(), NewModel()}
	for i, initial := range terminals {
		if err := initial.LoadInputHistory(); err != nil {
			t.Fatal(err)
		}
		initial.SetCallbacks(func(string) {}, nil)
		// App holds initial. The event loop keeps updating copies.
		live := *initial
		live.applyResize(&tea.WindowSizeMsg{Width: 84, Height: 24})
		live.input.AddToHistory("unsent draft")
		live.input.textarea.SetValue([]string{"проверить оплату", "inspect\nshipping"}[i])
		next, _ := live.Update(tea.KeyMsg{Type: tea.KeyEnter})
		if next.(Model).state != StateProcessing {
			t.Fatal("test did not submit")
		}
	}
	results := make(chan error, len(terminals))
	for _, terminal := range terminals {
		go func() { results <- terminal.SaveInputHistory() }()
	}
	for range terminals {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	if err := terminals[0].SaveInputHistory(); err != nil {
		t.Fatal(err)
	}
	opened := NewModel()
	if err := opened.LoadInputHistory(); err != nil {
		t.Fatal(err)
	}
	got := opened.input.GetHistory()
	if len(got) != 3 || got[0] != "older prompt" ||
		!slices.Contains(got, "проверить оплату") || !slices.Contains(got, "inspect\nshipping") {
		t.Fatalf("lost, repeated or unsent history: %q", got)
	}
}

func TestInputHistoryProtectsInlineKeysAndEphemeralRuns(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	m := NewModel()
	m.input.rememberSubmission("ephemeral", "ephemeral")
	if err := m.SaveInputHistory(); err != nil {
		t.Fatal(err)
	}
	path, _ := getHistoryPath()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("an ephemeral run touched history storage")
	}
	m = NewModel()
	m.SetCommandAliases(map[string]string{"auth": "login"})
	if err := m.LoadInputHistory(); err != nil {
		t.Fatal(err)
	}
	const secret = "opaque-synthetic-value"
	var sent string
	m.SetCallbacks(func(line string) { sent = line }, nil)
	m.applyResize(&tea.WindowSizeMsg{Width: 80, Height: 24})
	for _, line := range []string{"/LOGIN kimi " + secret, "/auth glm " + secret, "/login " + secret} {
		m.input.textarea.SetValue(line)
		m.handleKeyMsg(tea.KeyMsg{Type: tea.KeyEnter})
		if sent != line || len(m.input.history) != 0 || strings.Contains(m.View(), secret) {
			t.Fatal("inline login lost arguments or exposed them in scrollback/history")
		}
	}
	m.input.rememberSubmission("sk-"+strings.Repeat("a", 40), "fixture")
	m.input.rememberSubmission("/login kimi", "/login kimi")
	if err := m.SaveInputHistory(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != "q:\"/login kimi\"\n" {
		t.Fatalf("unexpected persisted history: %q, %v", data, err)
	}
	m.input.SetHistory([]string{"one", "/login kimi " + secret, "two"})
	if !slices.Equal(m.input.GetHistory(), []string{"one", "two"}) {
		t.Fatal("legacy inline credentials became searchable")
	}
}

func TestHistorySearchCentersSingleLongMatchAndRestoresFullText(t *testing.T) {
	m := NewInputModel(DefaultStyles(), "")
	m.SetWidth(54)
	entry := strings.Repeat("K 請求 check\n", 500) + "Стоимость доставки" + strings.Repeat(" tail", 100)
	m.SetHistory([]string{entry})
	m, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlR})
	m, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("СТОИМОСТЬ ДОСТАВКИ")})
	if !strings.Contains(stripAnsi(m.View()), "Стоимость доставки") {
		t.Fatalf("missing match:\n%s", m.View())
	}
	m, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if m.ExpandedValue() != entry {
		t.Fatal("match preview changed the recalled text")
	}
}

func TestHistoryRecentRowsAreBoundedAndUnselected(t *testing.T) {
	m := NewInputModel(DefaultStyles(), t.TempDir())
	m.SetWidth(54)
	m.SetHistory([]string{"oldest", "ещё", "third", "fourth", "check\nprices", "/model list kimi"})
	m.textarea.SetValue("current draft")
	m, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlR})
	for rows := 2; rows <= 9; rows++ {
		view := stripAnsi(m.renderHistorySearch(rows))
		if !strings.Contains(view, "/model list kimi") || !strings.Contains(view, "Ctrl+R newest") ||
			strings.Contains(view, "Enter use") || strings.Contains(view, "oldest") || strings.Count(view, "\n") >= rows {
			t.Fatalf("recent search at %d rows:\n%s", rows, view)
		}
	}
	m, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if m.Value() != "current draft" || m.historySearchMode {
		t.Fatal("unselected recent row replaced the current draft")
	}
}
