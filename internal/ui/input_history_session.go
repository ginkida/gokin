package ui

import (
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"gokin/internal/config"
	"gokin/internal/fileutil"
	"gokin/internal/security"
)

// The live Bubble Tea model is copied on each Update. Shutdown (including a
// signal) holds the initial model, so share only the new, submitted entries.
// Drafts recovered with Up stay in memory. A nil session means no disk I/O.
type inputHistorySession struct {
	mu           sync.Mutex
	pending      []string
	pendingBytes int
}

func (m *InputModel) loginWithCredentials(line string) bool {
	if !strings.HasPrefix(line, "/") {
		return false
	}
	fields := strings.Fields(line[1:])
	if len(fields) < 2 {
		return false
	}
	name := strings.ToLower(fields[0])
	if name != "login" && m.commandAliases[name] != "login" {
		return false
	}
	// An unknown provider could be a key pasted without a provider name.
	return len(fields) > 2 || config.GetProvider(strings.ToLower(fields[1])) == nil
}

// rememberSubmission returns the safe scrollback echo. Keep the original
// arguments exclusively on the command path, including for collapsed pastes.
func (m *InputModel) rememberSubmission(expanded, echo string) string {
	entry := sanitizeHistoryEntry(expanded)
	if m.loginWithCredentials(entry) {
		return "/login [key hidden]"
	}
	if entry == "" || len(entry) > maxInputHistoryEntryBytes {
		return echo
	}
	m.addHistoryEntry(entry)
	if s := m.historySession; s != nil && !security.ContainsHighConfidenceSecret(entry) {
		s.mu.Lock()
		if len(s.pending) == 0 || s.pending[len(s.pending)-1] != entry {
			s.pending = append(s.pending, entry)
			s.pendingBytes += inputHistoryRecordSize(entry)
			for len(s.pending) > maxHistorySize || s.pendingBytes > maxInputHistoryFileBytes {
				s.pendingBytes -= inputHistoryRecordSize(s.pending[0])
				s.pending[0] = ""
				s.pending = s.pending[1:]
			}
		}
		s.mu.Unlock()
	}
	return echo
}

// Merge under a separate advisory lock: the atomic history writer replaces
// the data inode, and a second terminal can exit with a different snapshot.
func (s *inputHistorySession) save(aliases map[string]string) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.pending) == 0 {
		return nil
	}
	path, err := getHistoryPath()
	if err != nil {
		return err
	}
	if err := fileutil.EnsurePrivateDir(filepath.Dir(path)); err != nil {
		return err
	}
	lock, err := fileutil.OpenPrivateReadWrite(path + ".lock")
	if err != nil {
		return err
	}
	defer lock.Close() // Closing the descriptor releases the advisory lock.
	deadline := time.Now().Add(2 * time.Second)
	for {
		acquired, err := tryLockInputHistory(lock)
		if err != nil {
			return err
		}
		if acquired {
			break
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("another terminal is saving input history")
		}
		time.Sleep(10 * time.Millisecond)
	}
	latest := InputModel{commandAliases: aliases}
	if err := latest.LoadHistory(); err != nil {
		return err
	}
	for _, entry := range s.pending {
		n := len(latest.history)
		if n == 0 || latest.history[n-1] != entry {
			latest.history = append(latest.history, entry)
		}
	}
	latest.history = boundInputHistory(latest.history)
	if err := latest.SaveHistory(); err != nil {
		return err
	}
	s.pending = nil
	s.pendingBytes = 0
	return nil
}
