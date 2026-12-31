package ui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
)

func TestReferenceCompletionDescendsUntilFileAndQuotesOnlyOnce(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "src files", "[prices]")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "цена.go"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	m := NewInputModel(DefaultStyles(), root)
	m.SetWidth(90)
	m, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("Посмотри @src")})
	if view := stripAnsi(m.View()); !strings.Contains(view, "src files"+string(filepath.Separator)) ||
		!strings.Contains(view, "open folder") {
		t.Fatalf("folder affordance missing:\n%s", view)
	}
	for i, key := range []tea.KeyType{tea.KeyTab, tea.KeyEnter, tea.KeyTab} {
		m, _ = m.Update(tea.KeyMsg{Type: key})
		if i < 2 && (!m.showSuggestions || strings.HasSuffix(m.textarea.Value(), " ")) {
			t.Fatalf("completed an intermediate directory: %q", m.textarea.Value())
		}
	}
	path := filepath.Join("src files", "[prices]", "цена.go")
	want := "Посмотри @\"" + escapeQuotedInputPath(path, '"') + "\" "
	if m.showSuggestions || m.textarea.Value() != want {
		t.Fatalf("got %q, want %q", m.textarea.Value(), want)
	}
}

func TestFileScanUsesCurrentTokenAndRejectsStaleWorkspaces(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"src/prices.go", "src/private.go", ".hidden/prices.go", "node_modules/prices.go"} {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	m := NewInputModel(DefaultStyles(), root)
	m.SetWidth(88)
	m, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("@pri")})
	request := m.files.request
	if request == nil || m.suggestionNotice != findingFiles {
		t.Fatal("fallback was not scheduled")
	}
	m, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("ces")})
	if m.files.request != request {
		t.Fatal("repeated the scan while typing")
	}
	result := request.run().(fileScanResult)
	dismissed, _ := m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	dismissed, _ = dismissed.Update(result)
	if dismissed.showSuggestions || dismissed.suggestionNotice != "" {
		t.Fatal("late scan reopened a dismissed menu")
	}
	m, _ = m.Update(result)
	if len(m.fileSuggestions) != 1 || m.fileSuggestions[0] != filepath.Join(root, "src", "prices.go") {
		t.Fatalf("results for latest token: %v", m.fileSuggestions)
	}
	m.SetWorkDir(t.TempDir())
	m, _ = m.Update(result)
	if m.showSuggestions || len(m.files.paths) != 0 || len(m.fileSuggestions) != 0 {
		t.Fatal("stale file scan escaped its project")
	}
}

func TestFileReferenceCompletionChecksDirectoryAccessBeforeListing(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "example.go"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	m := NewInputModel(DefaultStyles(), root)
	m.referenceAllowed = func(string) bool { return false }
	if got := m.referencePrefixMatches("exam"); len(got) != 0 {
		t.Fatalf("listed an ungranted directory: %v", got)
	}
	m, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("@exam")})
	if m.files.request != nil || m.files.needed || m.showSuggestions {
		t.Fatal("denied directory triggered a fuzzy search")
	}
}

func TestLateFileScanDoesNotTakeEnterFromDraft(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "deep", "a"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "deep", "a", "v1.2.txt"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	open := func(draft string) *Model {
		m := NewModel()
		m.width, m.height = 100, 40
		m.state = StateInput
		m.input.SetWorkDir(root)
		m.input.SetWidth(90)
		m.input, _ = m.input.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(draft)})
		if m.input.files.request == nil {
			t.Fatal("scan was not scheduled")
		}
		m.input, _ = m.input.Update(m.input.files.request.run())
		if !m.input.showSuggestions {
			t.Fatal("scan result was not offered")
		}
		return m
	}
	const draft = "bump to 1.2"
	path := filepath.Join("deep", "a", "v1.2.txt")

	m := open(draft)
	if view := stripAnsi(m.input.View()); !strings.Contains(view, "Enter send") {
		t.Fatalf("menu misreports Enter:\n%s", view)
	}
	var sent string
	m.onSubmit = func(text string) { sent = text }
	next, _ := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if sent != draft || next.(Model).input.textarea.Value() != "" {
		t.Fatalf("Enter sent %q", sent)
	}

	m = open(draft)
	m.input, _ = m.input.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if got := m.input.textarea.Value(); got != draft {
		t.Fatalf("input changed the draft: %q", got)
	}
	for _, keys := range [][]tea.KeyType{{tea.KeyTab}, {tea.KeyDown, tea.KeyEnter}} {
		m = open(draft)
		for _, key := range keys {
			m.input, _ = m.input.Update(tea.KeyMsg{Type: key})
		}
		if got := m.input.textarea.Value(); got != "bump to "+path+" " {
			t.Fatalf("%v accepted %q", keys, got)
		}
	}
	// More typing shows the menu with the keystroke, so it owns Enter again.
	m = open(draft)
	m.input, _ = m.input.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(".t")})
	if !m.input.SuggestionsBlockSubmit() {
		t.Fatal("ordinary completion lost Enter")
	}
	// Free text of a slash command is a draft too; its path argument is not.
	if m = open("/commit bump to 1.2"); m.input.SuggestionsBlockSubmit() {
		t.Fatal("late menu took Enter from /commit text")
	}
	if m = open("/open 1.2"); !m.input.SuggestionsBlockSubmit() {
		t.Fatal("path argument lost Enter")
	}
	// An explicit reference asks for a file.
	if m = open("see @1.2"); !m.input.SuggestionsBlockSubmit() {
		t.Fatal("explicit reference lost Enter")
	}
}
