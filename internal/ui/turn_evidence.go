package ui

import "github.com/charmbracelet/lipgloss"

// TurnEvidenceMsg describes observed workspace changes and the checks that
// completed after the last mutation. No model-generated Markdown belongs here.
type TurnEvidenceMsg struct {
	Files  string
	Status string
	Checks string
}

func (msg TurnEvidenceMsg) render(width int) string {
	files := safeKeyEntryText(msg.Files)
	if files == "" {
		return ""
	}
	checks := safeKeyEntryText(msg.Checks)
	label, color := "⚠ Not verified", ColorWarning
	switch msg.Status {
	case "passed":
		if checks != "" {
			label, color = "✓ Verified", ColorSuccess
		}
	case "failed":
		label, color = "✗ Check failed", ColorError
	case "denied":
		label = "⚠ Check denied"
	}
	status := lipgloss.NewStyle().Foreground(color).Bold(true).Render(label)
	subtle := lipgloss.NewStyle().Foreground(ColorMuted)
	sep := subtle.Render("  ·  ")
	if width <= 0 {
		width = 80
	}
	// Keep the outcome even on a narrow pane. Shorten filenames and commands
	// independently so a long path cannot push a failed check off the edge.
	remaining := width - lipgloss.Width(status) - lipgloss.Width(sep)
	if remaining < 12 {
		return fitStatusText(status, width)
	}
	hint := ""
	if remaining >= 42 {
		hint = sep + lipgloss.NewStyle().Foreground(ColorHighlight).Render("/diff")
		remaining -= lipgloss.Width(hint)
	}
	if checks != "" && remaining >= 32 {
		checks = truncateForWidth(checks, remaining/2)
		status += subtle.Render(" " + checks)
		remaining -= 1 + lipgloss.Width(checks)
	}
	path := truncateMiddleForWidth(files, remaining-lipgloss.Width("Changed "))
	return subtle.Render("Changed ") + lipgloss.NewStyle().Foreground(ColorText).Render(path) + sep + status + hint
}
