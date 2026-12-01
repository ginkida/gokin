package chat

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"
)

func normalizeTitle(title string) string {
	title = strings.Join(strings.Fields(title), " ")
	if runes := []rune(title); len(runes) > 200 {
		return string(runes[:200])
	}
	return title
}

// LoadSessionInfo reads one session's metadata using the same bounded parser as
// listing. It validates ownership before publishing an identity.
func (m *HistoryManager) LoadSessionInfo(id string) (SessionInfo, error) {
	path, err := SessionSnapshotPath(id)
	if err != nil {
		return SessionInfo{}, err
	}
	if err := ensurePrivateDir(filepath.Dir(path)); err != nil {
		return SessionInfo{}, err
	}
	info, err := loadSessionMeta(path)
	if err != nil {
		return SessionInfo{}, err
	}
	if info.ID != id {
		return SessionInfo{}, fmt.Errorf("%w: requested %q, file contains %q", errSessionIdentityMismatch, id, info.ID)
	}
	return info, nil
}

// MatchesDirectory compares a stored working directory with an absolute
// project filter. An empty filter allows any local project.
func (i SessionInfo) MatchesDirectory(dir string) bool {
	return dir == "" || i.WorkDir != "" && filepath.Clean(i.WorkDir) == filepath.Clean(dir)
}

// Transcript returns retained conversation messages in native part format.
func (s *SessionState) Transcript() []SerializedContent {
	messages := make([]SerializedContent, 0, len(s.History))
	for _, content := range s.History {
		if !isSerializedSkillCarry(content) {
			messages = append(messages, content)
		}
	}
	return messages
}

func (m *HistoryManager) RenameSavedSession(id, dir, title string) error {
	title = normalizeTitle(title)
	if title == "" {
		return errors.New("session title must be non-empty")
	}
	if strings.ContainsFunc(title, unicode.IsControl) {
		return errors.New("session title contains control characters")
	}
	return m.updateSavedSessionMetadata(id, dir, "title", title)
}

// TagSavedSession sets a session's tag. An empty value clears it.
func (m *HistoryManager) TagSavedSession(id, dir, tag string) error {
	tag = strings.TrimSpace(tag)
	if len([]rune(tag)) > 200 || strings.ContainsFunc(tag, unicode.IsControl) {
		return errors.New("session tag must be at most 200 characters without control characters")
	}
	return m.updateSavedSessionMetadata(id, dir, "tag", tag)
}

func (m *HistoryManager) updateSavedSessionMetadata(id, dir, key, value string) (err error) {
	lease, err := AcquireSessionWriterLease(id)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, lease.Release()) }()
	filename, err := SessionSnapshotPath(id)
	if err != nil {
		return err
	}
	data, err := readSessionSnapshot(filename)
	if err != nil {
		return err
	}
	state, err := decodeSessionSnapshot(data, id)
	if err != nil {
		return err
	}
	if !(SessionInfo{WorkDir: state.WorkDir}).MatchesDirectory(dir) {
		return fmt.Errorf("session %q belongs to a different project", id)
	}
	if key == "title" && state.Title == value || key == "tag" && state.Tag == value {
		return nil
	}
	// Keep fields and numeric values outside the requested update intact,
	// including fields from newer clients that this version cannot interpret.
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	if value == "" {
		delete(fields, key)
	} else {
		fields[key], err = json.Marshal(value)
		if err != nil {
			return err
		}
	}
	if key == "title" {
		state.Title = value
		fields["summary"], err = json.Marshal(state.GenerateSummary())
		if err != nil {
			return err
		}
	}
	fields["version"] = json.RawMessage(strconv.FormatInt(state.Version+1, 10))
	data, err = json.MarshalIndent(fields, "", "  ")
	if err != nil {
		return err
	}
	return writeSessionSnapshot(filename, data)
}
