package ui

import (
	"strings"
	"testing"

	"gokin/internal/security"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

func TestPermissionPreviewShowsRequestedEditBeforeDecision(t *testing.T) {
	m := NewModel()
	m.applyResize(&tea.WindowSizeMsg{Width: 98, Height: 24})
	m.state = StatePermissionPrompt
	m.permRequest = &PermissionRequestMsg{
		ToolName: "edit", RiskLevel: "medium", Reason: "Edit file: path/to/file.go",
		Args: map[string]any{
			"file_path":  "path/to/file.go",
			"old_string": "keep\n\treturn x > 1\nkeep\n", "new_string": "keep\n\treturn x >= 1\nkeep\n",
		},
	}
	plain := ansi.Strip(m.View())
	for _, want := range []string{"MEDIUM RISK", "- ␉return x > 1", "+ ␉return x >= 1",
		"1. Allow once", "2. Allow for session", "3. Deny", "a Session", "? Details"} {
		if !strings.Contains(plain, want) {
			t.Fatalf("missing %q:\n%s", want, plain)
		}
	}
	if strings.Count(plain, "path/to/file.go") != 1 || strings.Contains(plain, "keep") ||
		strings.Contains(plain, "Always") || !m.output.IsEmpty() {
		t.Fatalf("preview leaked context, repeated a path or misstated session scope:\n%s", plain)
	}
	m.permRequest.Reason = "Make a deliberate choice"
	m.permRequest.Args["replace_all"] = true
	m.permRequest.Args["regex"] = true
	plain = ansi.Strip(m.View())
	for _, want := range []string{"Make a deliberate choice", "Regex", "replace all"} {
		if !strings.Contains(plain, want) {
			t.Fatalf("missing modifier %q:\n%s", want, plain)
		}
	}
	m.handlePermissionPromptKeys(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'?'}})
	plain = ansi.Strip(m.View())
	if !strings.Contains(plain, "Request details") || !strings.Contains(plain, "keep") {
		t.Fatalf("full request missing:\n%s", plain)
	}
}

func TestPermissionPreviewFitsAndCannotInjectTerminalControls(t *testing.T) {
	m := NewModel()
	m.state = StatePermissionPrompt
	m.permRequest = &PermissionRequestMsg{
		ToolName: "edit", RiskLevel: "high",
		Args: map[string]any{
			"file_path":  strings.Repeat("目录/", 24) + "app.go",
			"old_string": strings.Repeat("abc\x1b[2J\n", 120),
			"new_string": strings.Repeat("界\x1b]52;c;ZXhhbXBsZQ==\a\n", 120),
		},
	}
	for _, width := range []int{36, 48, 60, 80, 105} {
		for _, height := range []int{12, 14, 17, 18, 22, 32} {
			m.applyResize(&tea.WindowSizeMsg{Width: width, Height: height})
			view := m.View()
			if lipgloss.Height(view) != height || lipgloss.Width(view) > width ||
				strings.Contains(view, "\x1b[2J") || strings.Contains(view, "\x1b]52") {
				t.Fatalf("malformed %dx%d preview: %q", width, height, view)
			}
			plain := ansi.Strip(view)
			for _, want := range []string{"HIGH RISK", "app.go", "Allow once", "Allow for session", "Deny", "Esc"} {
				if !strings.Contains(plain, want) {
					t.Fatalf("%dx%d lost %q:\n%s", width, height, want, plain)
				}
			}
			if width >= 60 && height >= 22 && (!strings.Contains(plain, "␛") || !strings.Contains(plain, "… +")) {
				t.Fatalf("missing literal controls or truncation warning:\n%s", plain)
			}
		}
	}
}

func TestPermissionPreviewVariants(t *testing.T) {
	secret := "synthetic-secret-value-for-preview-only"
	security.RegisterSecretLiteral(secret)
	t.Cleanup(func() { security.UnregisterSecretLiteral(secret) })
	for _, test := range []struct {
		tool string
		args map[string]any
		want []string
	}{
		{"write", map[string]any{"content": "a\nb"}, []string{"+ a", "+ b", "overwrite"}},
		{"edit", map[string]any{"insert_after_line": 0, "new_string": "// header"}, []string{"after line 0", "+ // header"}},
		{"edit", map[string]any{"line_start": 3, "line_end": 5, "new_string": ""}, []string{"lines 3–5", "Delete"}},
		{"edit", map[string]any{"edits": []any{
			map[string]any{"old_string": "one", "new_string": "two"},
			map[string]any{"old_string": "three", "new_string": "four"},
		}}, []string{"2 replacements", "first", "- one", "+ two"}},
		{"write", map[string]any{"content": secret}, []string{"Sensitive content hidden"}},
		{"write", map[string]any{"content": strings.Repeat("x", permissionPreviewLimit+1)}, []string{"Large change"}},
	} {
		m := Model{width: 90, height: 24, permRequest: &PermissionRequestMsg{ToolName: test.tool, Args: test.args}}
		m.permRequest.Args["file_path"] = "test.go"
		plain := ansi.Strip(m.renderPermissionPrompt())
		if strings.Contains(plain, secret) {
			t.Fatal("registered literal exposed by automatic preview")
		}
		for _, want := range test.want {
			if !strings.Contains(plain, want) {
				t.Fatalf("missing %q:\n%s", want, plain)
			}
		}
	}
}

func TestPreviewKeepsChangeInTheMiddleOfAWideLine(t *testing.T) {
	prefix, suffix := strings.Repeat("目录/", 48), strings.Repeat(" tail", 24)
	req := &PermissionRequestMsg{ToolName: "edit", Args: map[string]any{
		"old_string": prefix + "price > 100" + suffix, "new_string": prefix + "price >= 100" + suffix,
	}}
	view := ansi.Strip(permissionChangePreview(req, 46, 2))
	if lipgloss.Width(view) > 46 || !strings.Contains(view, "price > 100") || !strings.Contains(view, "price >= 100") {
		t.Fatalf("the actual change is obscured:\n%s", view)
	}
}
