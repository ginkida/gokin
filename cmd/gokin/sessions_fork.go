package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"gokin/internal/chat"
	"gokin/internal/fileutil"
	"gokin/internal/rewind"

	"github.com/google/uuid"
	"github.com/spf13/cobra"
)

type savedSessionMessage struct {
	UUID      uuid.UUID              `json:"uuid"`
	SessionID string                 `json:"session_id"`
	Type      string                 `json:"type"`
	Message   chat.SerializedContent `json:"message"`
	Aborted   bool                   `json:"aborted,omitempty"`
}

type transcriptBoundary struct {
	historyIndex int
	endPart      int
}

// SDK frames may split one native tool result message. Keep the native
// position alongside each visible frame so a fork preserves provider grouping.
func savedTranscriptFrames(history []chat.SerializedContent) ([]chat.SerializedContent, []transcriptBoundary) {
	messages := make([]chat.SerializedContent, 0, len(history))
	boundaries := make([]transcriptBoundary, 0, len(history))
	for i, message := range history {
		if !validResultFrameBoundaries(message) {
			messages = append(messages, message)
			boundaries = append(boundaries, transcriptBoundary{i, len(message.Parts)})
			continue
		}
		start := 0
		for _, frame := range message.SDKResultFrames {
			messages = append(messages, chat.SerializedContent{
				Role: message.Role, Parts: message.Parts[start:frame.EndPart], SDKIdentity: &frame.TranscriptMessageIdentity,
			})
			boundaries = append(boundaries, transcriptBoundary{i, frame.EndPart})
			start = frame.EndPart
		}
	}
	return messages, boundaries
}

func validResultFrameBoundaries(message chat.SerializedContent) bool {
	if message.Role != "user" || len(message.SDKResultFrames) == 0 {
		return false
	}
	end := 0
	for _, frame := range message.SDKResultFrames {
		if frame.EndPart <= end || frame.EndPart > len(message.Parts) {
			return false
		}
		end = frame.EndPart
	}
	return end == len(message.Parts)
}

// The prefix participates in the UUID so identical repeated messages are
// distinct and a rewritten prefix cannot silently select a different branch.
func savedMessageUUIDs(sessionID string, history []chat.SerializedContent) ([]uuid.UUID, error) {
	ids := make([]uuid.UUID, len(history))
	claims := make(map[uuid.UUID]int)
	for i, message := range history {
		if identity := message.SDKIdentity; identity != nil && identity.SessionID == sessionID {
			if id, err := uuid.Parse(identity.UUID); err == nil && id != uuid.Nil {
				ids[i] = id
				claims[id]++
			}
		}
	}
	previous := uuid.NewSHA1(uuid.NameSpaceOID, []byte("gokin:transcript:"+sessionID))
	for i, message := range history {
		message.SDKIdentity = nil
		message.SDKResultFrames = nil
		data, err := json.Marshal(message)
		if err != nil {
			return nil, err
		}
		previous = uuid.NewSHA1(previous, data)
		if claims[ids[i]] != 1 {
			id := previous
			for claims[id] != 0 {
				id = uuid.NewSHA1(id, []byte("local"))
			}
			ids[i] = id
		}
	}
	return ids, nil
}

func writeSavedSessionMessages(cmd *cobra.Command, id string, messages []chat.SerializedContent, page sessionPage, withIDs bool) error {
	encoder := json.NewEncoder(cmd.OutOrStdout())
	if withIDs {
		messages, _ = savedTranscriptFrames(messages)
	}
	selected := append([]chat.SerializedContent{}, sessionPageOf(messages, page)...)
	for i := range selected {
		selected[i].SDKIdentity = nil
		selected[i].SDKResultFrames = nil
	}
	if !withIDs {
		return encoder.Encode(selected)
	}
	ids, err := savedMessageUUIDs(id, messages)
	if err != nil {
		return err
	}
	start := min(page.offset, len(messages))
	entries := make([]savedSessionMessage, 0, len(selected))
	for i, message := range selected {
		role := message.Role
		if role == "model" {
			role = "assistant"
		}
		identity := messages[start+i].SDKIdentity
		entries = append(entries, savedSessionMessage{
			UUID: ids[start+i], SessionID: id, Type: role, Message: message, Aborted: identity != nil && identity.Aborted,
		})
	}
	return encoder.Encode(entries)
}

func forkSavedSession(history *chat.HistoryManager, source *chat.SessionState, upTo, title string) (id string, err error) {
	transcript, err := rewind.ExportTranscript(source)
	if err != nil {
		return "", fmt.Errorf("expand source transcript: %w", err)
	}
	if upTo != "" {
		target, err := uuid.Parse(upTo)
		if err != nil {
			return "", fmt.Errorf("invalid message UUID: %w", err)
		}
		messages, boundaries := savedTranscriptFrames(transcript)
		ids, err := savedMessageUUIDs(source.ID, messages)
		if err != nil {
			return "", err
		}
		index := -1
		for i, id := range ids {
			if id == target {
				index = i
				break
			}
		}
		if index < 0 {
			return "", fmt.Errorf("message %s is absent from session %q", target, source.ID)
		}
		boundary := boundaries[index]
		transcript = transcript[:boundary.historyIndex+1]
		last := &transcript[boundary.historyIndex]
		if boundary.endPart < len(last.Parts) {
			last.Parts = last.Parts[:boundary.endPart]
			for i, frame := range last.SDKResultFrames {
				if frame.EndPart == boundary.endPart {
					last.SDKResultFrames = last.SDKResultFrames[:i+1]
					break
				}
			}
		}
	}
	lease, id, err := acquireFreshForkSessionLease()
	if err != nil {
		return "", err
	}
	defer func() { err = errors.Join(err, lease.Release()) }()
	fork, err := chat.NewTranscriptFork(source, id, title, transcript, time.Now())
	if err != nil {
		return "", err
	}
	if err := publishTranscriptFork(history, fork, transcript); err != nil {
		return "", err
	}
	return id, nil
}

func publishTranscriptFork(history *chat.HistoryManager, fork *chat.SessionState, transcript []chat.SerializedContent) error {
	if len(transcript) <= chat.MaxMessages {
		err := history.SaveFullState(fork)
		if !errors.Is(err, chat.ErrSessionStateTooLarge) {
			return err
		}
		return publishArchivedFork(history, fork, transcript, nil)
	}
	window, err := chat.ForkHistoryWindow(transcript)
	if err != nil {
		return err
	}
	err = publishArchivedFork(history, fork, transcript, window)
	if errors.Is(err, chat.ErrSessionStateTooLarge) {
		return publishArchivedFork(history, fork, transcript, nil)
	}
	return err
}

func publishArchivedFork(history *chat.HistoryManager, fork *chat.SessionState, transcript, window []chat.SerializedContent) error {
	compacted, cleanup, err := rewind.ArchiveForkTranscript(fork, transcript, window)
	if err != nil {
		return err
	}
	fork.History = compacted
	err = history.SaveFullState(fork)
	if err != nil && !errors.Is(err, fileutil.ErrAtomicWriteCommitUncertain) {
		return errors.Join(err, cleanup())
	}
	return err
}
