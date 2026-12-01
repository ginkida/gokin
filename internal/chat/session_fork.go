package chat

import (
	"fmt"
	"strings"
	"time"
	"unicode"

	"google.golang.org/genai"
)

// NewTranscriptFork branches just the selected conversation while retaining
// the source's workspace and provider constraints.
func NewTranscriptFork(source *SessionState, id, title string, history []SerializedContent, now time.Time) (*SessionState, error) {
	if source == nil || len(history) == 0 {
		return nil, fmt.Errorf("cannot fork a session with no messages")
	}
	if err := ValidateSessionID(id); err != nil {
		return nil, err
	}
	if source.ID == id || source.WorkDir == "" {
		return nil, fmt.Errorf("a transcript fork requires a new ID and a saved working directory")
	}
	if title == "" {
		caption := normalizeTitle(source.Title)
		if caption == "" {
			caption = (&SessionState{History: history}).GenerateSummary()
		}
		caption = strings.Map(func(r rune) rune {
			if unicode.IsControl(r) {
				return ' '
			}
			return r
		}, caption)
		if runes := []rune(caption); len(runes) > 193 {
			caption = string(runes[:193])
		}
		title = strings.TrimSpace(caption + " (fork)")
	}
	title = normalizeTitle(title)
	if title == "" || strings.ContainsFunc(title, unicode.IsControl) {
		return nil, fmt.Errorf("fork title must be non-empty and contain no control characters")
	}

	fork := &SessionState{
		ID: id, StartTime: now, LastActive: now, Title: title, History: history,
		WorkDir: source.WorkDir, WorktreeRepositoryID: source.WorktreeRepositoryID,
		Provider: source.Provider, RunPolicy: CloneRunPolicy(source.RunPolicy),
	}
	if source.HookWorktree != nil {
		binding := *source.HookWorktree
		fork.HookWorktree = &binding
	}
	fork.Summary = fork.GenerateSummary()
	return fork, nil
}

// ForkHistoryWindow uses the ordinary history gate's boundary handling for a
// branch that needs an archived prefix.
func ForkHistoryWindow(history []SerializedContent) ([]SerializedContent, error) {
	contents := make([]*genai.Content, len(history))
	for i, message := range history {
		content, err := DeserializeContent(message)
		if err != nil {
			return nil, err
		}
		contents[i] = content
	}
	window, _ := trimHistoryToLimit(contents, MaxMessages)
	return serializeWindowHistory(window), nil
}

// PrepareSessionFork turns an ownership-safe SessionState snapshot into a new
// conversation identity. Conversation context and user-created checkpoints are
// preserved, while executor recovery lineage is removed: a fork must never
// replay an interrupted side effect that belonged to its source session.
func PrepareSessionFork(state *SessionState, newID string, startedAt time.Time) (*SessionState, error) {
	if state == nil {
		return nil, fmt.Errorf("cannot fork an empty session state")
	}
	if err := ValidateSessionID(newID); err != nil {
		return nil, fmt.Errorf("invalid fork session ID: %w", err)
	}
	if state.ID == newID {
		return nil, fmt.Errorf("fork session ID %q matches the source session", newID)
	}
	if startedAt.IsZero() {
		startedAt = time.Now()
	}

	// GetState returns an ownership-safe graph, so mutating this snapshot does
	// not affect the live source Session. Nested branches can carry the same
	// executor journals and must be scrubbed as well.
	state.ID = newID
	state.StartTime = startedAt
	state.LastActive = startedAt
	state.Tag = ""
	clearForkExecutionLineage(state)
	return state, nil
}

func clearForkExecutionLineage(state *SessionState) {
	if state == nil {
		return
	}
	state.ToolCheckpoints = nil
	state.PendingRecoveries = nil
	state.SDKTaskReports = nil
	state.ActiveWorktree = nil
	state.SSHWorkspace = nil
	for _, branch := range state.Branches {
		clearForkExecutionLineage(branch)
	}
}
