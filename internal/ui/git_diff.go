package ui

import (
	"strings"

	"github.com/charmbracelet/lipgloss"
)

// renderGitDiff adds color to sanitized Git output without reinterpreting
// headings, list markers, backticks or fenced code in the files themselves.
// Keep every prefix in plain terminals and in the searchable transcript.
func renderGitDiff(text string) string {
	file := lipgloss.NewStyle().Bold(true).Foreground(ColorHighlight)
	meta := lipgloss.NewStyle().Foreground(ColorMuted)
	hunk := lipgloss.NewStyle().Foreground(ColorSecondary)
	added := lipgloss.NewStyle().Foreground(ColorSuccess)
	removed := lipgloss.NewStyle().Foreground(ColorError)

	lines := strings.Split(expandDisplayTabs(text, 4), "\n")
	inHunk := false
	for i, line := range lines {
		switch {
		case strings.HasPrefix(line, "diff --git "), i == 0 && strings.HasPrefix(line, "Diff ("):
			lines[i] = file.Render(line)
			inHunk = false
		case strings.HasPrefix(line, "@@"):
			lines[i] = hunk.Render(line)
			inHunk = true
		case !inHunk && (strings.HasPrefix(line, "index ") || strings.HasPrefix(line, "--- ") ||
			strings.HasPrefix(line, "+++ ")):
			lines[i] = meta.Render(line)
		case strings.HasPrefix(line, "-"):
			lines[i] = removed.Render(line)
		case strings.HasPrefix(line, "+"):
			lines[i] = added.Render(line)
		}
	}
	return strings.Join(lines, "\n")
}
