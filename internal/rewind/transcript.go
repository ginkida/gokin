package rewind

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"gokin/internal/chat"
)

// ExportTranscript expands saved compactions without opening the original
// workspace or writing to the rewind journal. Pending window handoffs in the
// snapshot are applied in memory so export works after an interrupted save.
func ExportTranscript(state *chat.SessionState) ([]chat.SerializedContent, error) {
	if state == nil {
		return nil, fmt.Errorf("missing session snapshot")
	}
	if err := chat.ValidateSessionID(state.ID); err != nil {
		return nil, err
	}
	history := state.Transcript()
	if len(state.HistoryWindows) == 0 && !slices.ContainsFunc(history, func(message chat.SerializedContent) bool {
		return transcriptArchiveID(message) != ""
	}) {
		return history, nil
	}
	root, err := chat.RewindStorageDir()
	if err != nil {
		return nil, err
	}
	store, err := openJournal(root, state.ID, "")
	if err != nil {
		return nil, err
	}
	pending := make(map[string]SummaryArchive)
	var pendingBytes int
	if err := store.visitHistoryWindows(state.HistoryWindows, pending, func(archive SummaryArchive) error {
		data, err := json.Marshal(archive)
		if err != nil {
			return err
		}
		pendingBytes += len(data)
		if pendingBytes > maxBlobBytes {
			return fmt.Errorf("pending transcript archives exceed size limit")
		}
		pending[contentHash(archive.Marker)] = archive
		return nil
	}); err != nil {
		return nil, err
	}
	blocks, err := store.transcriptBlocksWithPending(history, pending, true)
	if err != nil {
		return nil, err
	}
	result := flattenBlocks(blocks)
	if result == nil {
		result = []chat.SerializedContent{}
	}
	return result, nil
}

// Recognize the resource link as well as the heading. A mention in everyday
// text should not be interpreted as a gap in the transcript.
func transcriptArchiveID(message chat.SerializedContent) string {
	for _, part := range message.Parts {
		if part.Type != "text" {
			continue
		}
		heading, body, ok := strings.Cut(part.Text, "\n")
		if !ok {
			continue
		}
		id, compacted := strings.CutPrefix(heading, "[Compacted conversation: ")
		if !compacted {
			id, ok = strings.CutPrefix(heading, "[Summarized conversation: ")
			if !ok {
				continue
			}
		}
		id, ok = strings.CutSuffix(id, "]")
		if !ok || !validSummaryID(id) {
			continue
		}
		resource := "Original messages: use read with file_path gokin://summary/" + id + " (offset/limit supported)."
		if compacted && body == resource ||
			!compacted && strings.HasSuffix(body, "\n"+resource+"\n[End of summarized conversation]") {
			return id
		}
	}
	return ""
}
