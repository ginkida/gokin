package ui

import (
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode"

	"gokin/internal/security"

	tea "github.com/charmbracelet/bubbletea"
)

const findingFiles = "Searching workspace…"

// A lookup belongs to one workspace. No directory walk runs in Update or
// View, and typing more characters while it runs reuses the same scan.
type workspaceFiles struct {
	request *fileScan
	paths   []string
	expires time.Time
	needed  bool
}

type fileScan struct{ root string }
type fileScanResult struct {
	request *fileScan
	paths   []string
}

func (scan *fileScan) run() tea.Msg {
	result := fileScanResult{request: scan}
	started := time.Now()
	visited := 0
	_ = filepath.WalkDir(scan.root, func(path string, d fs.DirEntry, err error) error {
		visited++
		if visited > 30000 || time.Since(started) > 2*time.Second {
			return fs.SkipAll
		}
		if err != nil || path == scan.root {
			return nil
		}
		if strings.HasPrefix(d.Name(), ".") || d.Name() == "node_modules" {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() || strings.IndexFunc(d.Name(), unicode.IsControl) >= 0 {
			return nil
		}
		if rel, err := filepath.Rel(scan.root, path); err == nil {
			result.paths = append(result.paths, rel)
		}
		return nil
	})
	return result
}

func (m *InputModel) startFileScan() tea.Cmd {
	if !m.files.needed {
		return nil
	}
	m.files.needed = false
	if m.suggestionNotice == "" || m.showSuggestions || m.historySearchMode {
		return nil
	}
	m.suggestionNotice = findingFiles
	if m.files.request != nil {
		return nil
	}
	m.files.request = &fileScan{root: m.workDir}
	return m.files.request.run
}

func (m *InputModel) receiveFileScan(result fileScanResult) {
	if result.request == nil || result.request != m.files.request || result.request.root != m.workDir {
		return
	}
	m.files = workspaceFiles{paths: result.paths, expires: time.Now().Add(20 * time.Second)}
	// Esc, clearing the draft, or accepting a direct match must not reopen a
	// dismissed menu. Re-evaluate the current token, never the original one.
	if m.suggestionNotice == findingFiles && !m.historySearchMode {
		m.refreshCompletionStateForValue()
		m.lateFiles = m.showSuggestions && m.suggestionType == SuggestionFile && !m.isPathArgument(m.textarea.Value())
	}
}

func (m *InputModel) searchFilesFuzzy(query string) []string {
	if query == "" || strings.HasSuffix(query, "/") || !filepath.IsLocal(query) {
		return nil
	}
	if m.referenceAllowed != nil && !m.referenceAllowed(m.workDir) {
		return nil
	}
	if time.Now().After(m.files.expires) {
		m.files.needed = true
		return nil
	}
	type match struct {
		path  string
		score int
	}
	var found []match
	query = strings.ToLower(filepath.ToSlash(query))
	for _, path := range m.files.paths {
		score := fuzzyScore(filepath.ToSlash(path), query)
		if score == 0 {
			continue
		}
		base := strings.ToLower(filepath.Base(path))
		switch {
		case base == query:
			score += 1000
		case strings.HasPrefix(base, query):
			score += 500
		case strings.Contains(base, query):
			score += 250
		}
		found = append(found, match{path, score})
	}
	sort.SliceStable(found, func(i, j int) bool {
		if found[i].score != found[j].score {
			return found[i].score > found[j].score
		}
		return len(found[i].path) < len(found[j].path)
	})
	var paths []string
	for _, item := range found[:min(len(found), 12)] {
		paths = append(paths, filepath.Join(m.workDir, item.path))
	}
	return paths
}

// Direct references use literal prefixes. A bracket in a directory name is
// a path character, never permission to glob several directories.
func (m InputModel) referencePrefixMatches(prefix string) []string {
	dir, part := filepath.Split(prefix)
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(m.workDir, dir)
	}
	if m.referenceAllowed != nil {
		if !m.referenceAllowed(dir) {
			return nil
		}
	} else if ok, _ := security.IsPathWithinAny(dir, []string{m.workDir}); !ok {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var matches []string
	for _, entry := range entries {
		name := entry.Name()
		if (part == "" && strings.HasPrefix(name, ".")) || !strings.HasPrefix(name, part) ||
			strings.IndexFunc(name, unicode.IsControl) >= 0 {
			continue
		}
		path := filepath.Join(dir, name)
		if entry.IsDir() {
			path += string(filepath.Separator)
		}
		matches = append(matches, path)
	}
	return matches
}

func (m InputModel) completionPathLabel(path string) string {
	rel, err := filepath.Rel(m.workDir, path)
	if err != nil {
		return safeKeyEntryText(path)
	}
	if strings.HasSuffix(path, string(filepath.Separator)) {
		rel += string(filepath.Separator)
	}
	return safeKeyEntryText(rel)
}

// Continue an unfinished @reference inside the selected directory, leaving
// the quote open when a path contains spaces. Only a file gets a final space.
func (m *InputModel) enterReferenceDirectory(value, path string, token inputToken) {
	path = strings.TrimSuffix(path, string(filepath.Separator)) + string(filepath.Separator)
	replacement := formatAcceptedFilePath(path, token)
	if strings.HasPrefix(replacement, "@\"") || strings.HasPrefix(replacement, "@'") {
		replacement = replacement[:len(replacement)-1]
	}
	m.textarea.SetValue(value[:token.start] + replacement)
	m.textarea.CursorEnd()
	m.syncTextareaHeight()
	m.refreshCompletionStateForValue()
}
