package format

import (
	"strings"

	"github.com/charmbracelet/x/ansi"
)

// ModelRow keeps the whole ID copyable. Wrap long plan requirements onto
// indented lines so they don't look like another choice in the catalog.
func ModelRow(id, details string, width int) string {
	if details == "" {
		return id
	}
	gap := strings.Repeat(" ", max(2, 26-ansi.StringWidth(id)))
	if ansi.StringWidth(id+gap+details) <= width {
		return id + gap + details
	}
	var row strings.Builder
	row.WriteString(id)
	column := 0
	for _, word := range strings.Fields(details) {
		n := ansi.StringWidth(word)
		if column == 0 || column+1+n > width {
			row.WriteString("\n  ")
			column = 2
		} else {
			row.WriteByte(' ')
			column++
		}
		row.WriteString(word)
		column += n
	}
	return row.String()
}
