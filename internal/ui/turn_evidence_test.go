package ui

import (
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

func TestTurnEvidencePrioritizesStatusAndKeepsCopyClean(t *testing.T) {
	for status, label := range map[string]string{
		"not_run": "Not verified", "passed": "Verified", "denied": "Check denied", "failed": "Check failed",
	} {
		msg := TurnEvidenceMsg{Files: strings.Repeat("вещь", 18) + "file.go\n\x1b[2J",
			Checks: "go test ./...", Status: status}
		for width := 1; width <= 120; width++ {
			row := msg.render(width)
			if lipgloss.Height(row) != 1 || lipgloss.Width(row) > width || strings.Contains(row, "\x1b[2J") {
				t.Fatalf("unsafe evidence at %d: %q", width, row)
			}
			if width >= 20 && !strings.Contains(ansi.Strip(row), label) {
				t.Fatalf("status missing at %d: %s", width, row)
			}
		}
	}
	m := NewModel()
	m.applyResize(&tea.WindowSizeMsg{Width: 100, Height: 25})
	m.handleMessageTypes(StreamTextMsg("Finished the fix."))
	m.handleMessageTypes(TurnEvidenceMsg{Files: "file_name.go", Checks: "go test ./...", Status: "passed"})
	m.handleMessageTypes(ResponseDoneMsg{})
	plain := ansi.Strip(m.View())
	for _, want := range []string{"Finished the fix.", "Changed file_name.go", "✓ Verified go test ./...", "/diff"} {
		if !strings.Contains(plain, want) {
			t.Fatalf("missing %q in frame:\n%s", want, plain)
		}
	}
	if m.lastResponseText != "Finished the fix." {
		t.Fatalf("copied assistant text contains UI metadata: %q", m.lastResponseText)
	}
}
