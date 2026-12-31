package ui

import (
	"fmt"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

func TestWelcomeAndComposerKeepTheirPositionsOnFirstKey(t *testing.T) {
	for _, size := range []tea.WindowSizeMsg{
		{Width: 20, Height: 8}, {Width: 40, Height: 12},
		{Width: 60, Height: 22}, {Width: 80, Height: 24}, {Width: 124, Height: 37},
	} {
		t.Run(fmt.Sprintf("%dx%d", size.Width, size.Height), func(t *testing.T) {
			m := NewModel()
			m.SetKeyboardProfile("claude")
			m.currentModel = "k3.1-pro"
			m.SetProviderModels("kimi", m.currentModel)
			m.workDir = "/tmp/shop"
			m.gitBranch = "feature/delivery"
			m.permissionsEnabled, m.sandboxEnabled = true, true
			m.ShowFirstLaunchWelcome(func() {})
			m.applyResize(&size)
			before := ansi.Strip(m.View())
			next, _ := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("я")})
			after := ansi.Strip(next.(Model).View())
			for _, frame := range []string{before, after} {
				lines := strings.Split(frame, "\n")
				if len(lines) != size.Height || !strings.Contains(lines[size.Height-3], "›") {
					t.Fatalf("prompt is not anchored to the status bar:\n%s", frame)
				}
				if size.Width >= 60 {
					for _, key := range []string{"shop", "feature/delivery", "Kimi Code", "k3.1-pro",
						"F1", "Alt+P", "F2", "/resume", "/diff", "/context"} {
						if !strings.Contains(frame, key) {
							t.Fatalf("missing %q in %s", key, frame)
						}
					}
					if !strings.Contains(lines[(size.Height-4-14)*2/5], "┌─┐") {
						t.Fatalf("brand moved during input:\n%s", frame)
					}
				}
			}
		})
	}
}

func TestComposerHintsFollowDraftAndMenus(t *testing.T) {
	m := *NewModel()
	m.SetKeyboardProfile("claude")
	m.SetCallbacks(func(string) {}, nil)
	m.applyResize(&tea.WindowSizeMsg{Width: 126, Height: 30})
	m.idleHint = "random unrelated tip"
	draft := typeText(t, m, "Привет")
	hints := ansi.Strip(draft.renderStatusBar())
	if strings.Contains(hints, m.idleHint) || !strings.Contains(hints, "Enter send") ||
		!strings.Contains(hints, "Ctrl+J newline") || !strings.Contains(hints, "Ctrl+S stash") {
		t.Fatalf("unexpected draft hints %q", hints)
	}
	for _, query := range []string{"/", "/model ", "/zzzzzz"} {
		m.input.Reset()
		menu := typeText(t, m, query)
		view := ansi.Strip(menu.View())
		for _, unwanted := range []string{m.idleHint, "Quick tips", "Ctrl+J newline", "Ctrl+S stash"} {
			if strings.Contains(view, unwanted) {
				t.Fatalf("%s leaked %q into completion:\n%s", query, unwanted, view)
			}
		}
	}
}

func TestSlashLauncherPrioritizesCommonAndSuccessfulCommands(t *testing.T) {
	m := NewModel()
	m.applyResize(&tea.WindowSizeMsg{Width: 90, Height: 25})
	launcher := func(m Model, want ...string) {
		t.Helper()
		m.input.Reset()
		open := typeText(t, m, "/")
		suggestions := open.input.suggestions
		for i, name := range want {
			if i >= len(suggestions) || suggestions[i].Name != name {
				t.Fatalf("rank %d should be %q:\n%s", i, name, ansi.Strip(open.View()))
			}
		}
	}
	launcher(*m, "model", "resume", "diff", "context", "provider", "help")
	next := tea.Model(*m)
	for _, name := range []string{"sessions", "status", "sessions"} {
		next, _ = next.Update(CommandSucceededMsg{Name: name})
	}
	launcher(next.(Model), "sessions", "status", "model", "resume", "diff", "context")
	launcher(*m, "model", "resume")
	ranked := next.(Model)
	ranked.input.Reset()
	typed := typeText(t, ranked, "/model")
	if typed.input.suggestions[0].Name != "model" {
		t.Fatalf("exact match lost to usage ranking: %s", typed.View())
	}
}

func TestSlashExplicitVerbEnterVersusTab(t *testing.T) {
	for _, verb := range []string{"/model", "/provider", "/resume", "/diff", "/help"} {
		t.Run(verb, func(t *testing.T) {
			m := NewModel()
			m.applyResize(&tea.WindowSizeMsg{Width: 90, Height: 25})
			var submitted string
			m.SetCallbacks(func(text string) { submitted = text }, nil)
			draft := typeText(t, *m, verb)
			if draft.input.SuggestionsBlockSubmit() || !strings.Contains(ansi.Strip(draft.View()), "Enter run") {
				t.Fatalf("unavailable or undiscoverable command:\n%s", draft.View())
			}
			args, _ := draft.Update(tea.KeyMsg{Type: tea.KeyTab})
			if submitted != "" || args.(Model).input.textarea.Value() != verb+" " {
				t.Fatalf("Tab should only complete %s", verb)
			}
			m.input.Reset()
			draft = typeText(t, *m, verb)
			_, _ = draft.Update(tea.KeyMsg{Type: tea.KeyEnter})
			if submitted != verb {
				t.Fatalf("first Enter submitted %q instead of %q", submitted, verb)
			}
		})
	}
	for _, verb := range []string{"/", "/mo", "/clear", "/set"} {
		m := typeText(t, *NewModel(), verb)
		if !m.input.SuggestionsBlockSubmit() {
			t.Fatalf("must not auto-run %q", verb)
		}
	}
}

func TestGitDiffPreservesLiteralPatchAndCopyBuffer(t *testing.T) {
	m := NewModel()
	m.applyResize(&tea.WindowSizeMsg{Width: 90, Height: 25})
	raw := "Diff (working tree):\n\ndiff --git a/p b/p\n--- a/p\n+++ b/p\n@@ -1 +1 @@\n" +
		" # Heading\n-\treturn total > 100\n+\treturn total >= 100\n+```\n+**literal**\x1b[2J\n- item"
	m.handleMessageTypes(GitDiffMsg(raw))
	m.handleMessageTypes(ResponseDoneMsg{})
	frame := m.View()
	if lipgloss.Height(frame) != 25 || strings.Contains(frame, "\x1b[2J") {
		t.Fatalf("bad diff frame:\n%q", frame)
	}
	for _, want := range []string{" # Heading", "-   return", "+   return", "+```", "+**literal**", "- item"} {
		if !strings.Contains(ansi.Strip(frame), want) {
			t.Fatalf("Markdown damaged %q:\n%s", want, frame)
		}
	}
	if m.lastResponseText != ansi.Strip(raw) {
		t.Fatalf("copy lost source whitespace or contained terminal control bytes: %q", m.lastResponseText)
	}
}

func TestHistoryPickerOwnsEnterAndRestoresDraft(t *testing.T) {
	for _, profile := range []string{"gokin", "claude"} {
		for _, state := range []State{StateInput, StateStreaming, StateProcessing} {
			m := *NewModel()
			m.SetKeyboardProfile(profile)
			m.applyResize(&tea.WindowSizeMsg{Width: 78, Height: 22})
			var sent string
			m.SetCallbacks(func(s string) { sent = s }, nil)
			m.state = state
			m.input.SetHistory([]string{"Первый заказ", "unrelated", "Второй заказ", "Третий заказ"})
			m = typeText(t, m, "черновик")
			key := func(k tea.KeyType) {
				next, _ := m.Update(tea.KeyMsg{Type: k})
				m = next.(Model)
			}
			key(tea.KeyCtrlR)
			m = typeText(t, m, "заказ")
			key(tea.KeyUp)
			plain := ansi.Strip(m.View())
			for _, token := range []string{"2/3", "Первый заказ", "> Второй заказ", "Третий заказ", "Enter use"} {
				if !strings.Contains(plain, token) {
					t.Fatalf("%s state %v: %q missing:\n%s", profile, state, token, plain)
				}
			}
			key(tea.KeyCtrlR)
			key(tea.KeyDown)
			key(tea.KeyEnter)
			if m.input.Value() != "Второй заказ" || m.input.historySearchMode || sent != "" || m.state != state {
				t.Fatalf("unexpected recall: state=%v sent=%q draft=%q", m.state, sent, m.input.Value())
			}
			key(tea.KeyDown)
			key(tea.KeyDown)
			if m.input.Value() != "черновик" {
				t.Fatalf("draft lost: %q", m.input.Value())
			}
			key(tea.KeyCtrlR)
			m = typeText(t, m, "?")
			key(tea.KeyEscape)
			if sent != "" || m.input.Value() != "черновик" || m.state != state || m.input.historySearchMode {
				t.Fatalf("Escape escaped the picker: state=%v sent=%q draft=%q", m.state, sent, m.input.Value())
			}
		}
	}
}

func TestComposerGrowsOnSoftWrapAndShrinksOnResize(t *testing.T) {
	m := NewInputModel(DefaultStyles(), "")
	m.SetWidth(34)
	m.SetViewportHeight(18)
	draft := "START Проверь цены и доставку для каждого заказа END"
	for _, r := range draft {
		m, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
		_ = m.View()
	}
	assertDraft := func(wantRows int) {
		t.Helper()
		plain := ansi.Strip(m.View())
		if m.Height() != wantRows || !strings.Contains(plain, "START") ||
			!strings.Contains(plain, "END") || m.Value() != draft {
			t.Fatalf("height=%d want=%d value=%q\n%s", m.Height(), wantRows, m.Value(), plain)
		}
	}
	assertDraft(3)
	m.SetWidth(85)
	assertDraft(1)
	m.SetWidth(34)
	assertDraft(3)
	m, _ = m.Update(tea.KeyMsg{Type: tea.KeyUp})
	assertDraft(3)
	m.textarea.SetValue(draft + "\n" + draft)
	m.syncTextareaHeight()
	if m.Height() != 6 {
		t.Fatalf("mixed soft and hard wraps height=%d", m.Height())
	}
	m.SetViewportHeight(6)
	if m.Height() != 3 {
		t.Fatalf("short pane height=%d", m.Height())
	}
}

func TestGitWorkspaceRefreshRejectsStaleReplies(t *testing.T) {
	m := NewModel()
	m.applyResize(&tea.WindowSizeMsg{Width: 116, Height: 28})
	if m.refreshGitWorkspace() != nil {
		t.Fatal("unexpected workspace probe when not configured")
	}
	m.SetGitWorkspaceReader(func() (string, string) { return "/tmp/feature", "new/branch\n\x1b[2J" })
	earlier := m.refreshGitWorkspace()
	latest := m.refreshGitWorkspace()
	m.handleMessageTypes(latest())
	stale := earlier().(gitWorkspaceMsg)
	stale.branch = "old"
	m.handleMessageTypes(stale)
	row := m.renderStatusBar()
	if plain := ansi.Strip(row); !strings.Contains(plain, "feature") || !strings.Contains(plain, "new/branch") ||
		strings.Contains(plain, "old") || strings.Contains(row, "\x1b[2J") || lipgloss.Height(row) != 1 {
		t.Fatalf("bad branch or stale update: %q", row)
	}
	m.state = StatePermissionPrompt
	if plain := ansi.Strip(m.renderStatusBar()); strings.Contains(plain, "new/branch") ||
		!strings.Contains(plain, "n Deny") {
		t.Fatalf("branch displaced recovery action: %q", plain)
	}
}

func TestFailedCommandShowsAssertionAndExpandsTheRightOutput(t *testing.T) {
	m := NewModel()
	m.SetKeyboardProfile("claude")
	m.applyResize(&tea.WindowSizeMsg{Width: 80, Height: 24})
	m.showToolCalls = false
	m.rememberToolOutput("read", "previous unrelated result")
	const sensitive = "sk-0123456789abcdef0123456789abcdef01234567"
	const status = "command exited with code 1"
	output := "Actionable summary:\n- Command failed with exit code 1: go test ./...\n" +
		"- Primary diagnostics are in stdout below.\n- Next: fix and rerun.\n\n\n" +
		"ok\tother\nok\tsecond\nok\tthird\n--- FAIL: TestShipping (0.00s)\n" +
		"    price_test.go:7: expected true\n" + sensitive + "\n\x1b[2JFAIL\nlast diagnostic"
	m.handleMessageTypes(ToolResultMsg{Name: "bash", Error: status, Content: output, Failed: true})
	preview := ansi.Strip(m.output.state.content.String())
	for _, want := range []string{status, "TestShipping", "price_test.go:7", "Alt+E full output"} {
		if !strings.Contains(preview, want) {
			t.Fatalf("missing %q in preview:\n%s", want, preview)
		}
	}
	if strings.Contains(preview, "last diagnostic") {
		t.Fatal("preview did not collapse long output")
	}
	m.handleKeyMsg(tea.KeyMsg{Type: tea.KeyRunes, Alt: true, Runes: []rune{'e'}})
	for _, full := range []string{m.output.state.content.String(), m.transcriptTools[0].content} {
		if !strings.Contains(full, "last diagnostic") || !strings.Contains(full, "other") ||
			strings.Contains(full, "Actionable summary") || strings.Contains(full, "previous unrelated result") ||
			strings.Contains(full, sensitive) || strings.Contains(full, "\x1b[2J") {
			t.Fatalf("wrong diagnostic or unsafe output:\n%s", full)
		}
	}
}

func TestFailedCheckKeepsDiagnosticsOnce(t *testing.T) {
	m := NewModel()
	const output = "foo.go:9: undefined variable"
	m.handleMessageTypes(ToolResultMsg{Name: "verify_code", Failed: true, Content: output,
		Error: "Verification failed (go build):\n" + output})
	for _, full := range []string{m.output.state.content.String(), m.transcriptTools[0].content,
		m.toolOutput.GetEntry(m.lastToolOutputIndex).FullContent} {
		if strings.Count(full, output) != 1 || !strings.Contains(full, "Verification failed") {
			t.Fatalf("duplicated or lost diagnostic: %s", full)
		}
	}
}
