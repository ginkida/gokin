package chat

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"gokin/internal/fileutil"
)

const delegatedTranscriptDir = "delegated-transcripts"

type delegatedFrameHeader struct {
	SessionID string `json:"session_id"`
	AgentID   string `json:"agent_id"`
	UUID      string `json:"uuid"`
	Type      string `json:"type"`
}

func delegatedTranscriptPath(sessionID string, create bool) (string, error) {
	if err := ValidateSessionID(sessionID); err != nil {
		return "", err
	}
	sessions, err := getSessionsDir()
	if err != nil {
		return "", err
	}
	path := filepath.Join(sessions, delegatedTranscriptDir, sessionID)
	for _, dir := range []string{sessions, filepath.Dir(path), path} {
		file, err := openPrivateDir(dir, create)
		if err != nil {
			return "", err
		}
		if err := file.Close(); err != nil {
			return "", err
		}
	}
	return path, nil
}

// AppendDelegatedTranscript stores one turn's observed subagent frames.
// The session lease orders atomic batches across process restarts.
func AppendDelegatedTranscript(lease *SessionWriterLease, frames []json.RawMessage) error {
	if len(frames) == 0 {
		return nil
	}
	if !lease.IsActive() {
		return errors.New("delegated transcript requires an active session writer")
	}
	dir, err := delegatedTranscriptPath(lease.SessionID(), true)
	if err != nil {
		return err
	}
	names, err := scanJSONFiles(dir)
	if err != nil {
		return err
	}
	if len(names) >= maxSessionDirectoryEntries {
		return errors.New("delegated transcript directory is full")
	}
	var sequence uint64
	if len(names) != 0 {
		name := strings.TrimSuffix(names[len(names)-1], ".json")
		sequence, err = strconv.ParseUint(name, 10, 63)
		if err != nil || name != fmt.Sprintf("%019d", sequence) || sequence == (1<<63)-1 {
			return errors.New("invalid delegated transcript batch sequence")
		}
	}
	// Use the same byte and structure limits as an ordinary session snapshot.
	data, err := json.Marshal(frames)
	if err != nil {
		return err
	}
	path := filepath.Join(dir, fmt.Sprintf("%019d.json", sequence+1))
	return writeSessionSnapshot(path, data)
}

// WalkDelegatedTranscript pages through saved SDK child frames in stream order.
// agentID is optional and matches the exact SDK agent_id.
func WalkDelegatedTranscript(sessionID, agentID string, offset, limit int, visit func(json.RawMessage) error) error {
	if offset < 0 || limit < 0 {
		return errors.New("limit and offset must be non-negative")
	}
	dir, err := delegatedTranscriptPath(sessionID, false)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	names, err := scanJSONFiles(dir)
	if err != nil {
		return err
	}
	emitted := 0
	for _, name := range names {
		data, err := fileutil.ReadPrivateFile(filepath.Join(dir, name), maxSessionFileBytes)
		if err != nil {
			return err
		}
		if err := validateBoundedJSON(data); err != nil {
			return err
		}
		var batch []json.RawMessage
		if err := json.Unmarshal(data, &batch); err != nil {
			return err
		}
		for _, frame := range batch {
			var header delegatedFrameHeader
			if err := json.Unmarshal(frame, &header); err != nil {
				return err
			}
			if header.SessionID != sessionID || header.AgentID == "" || header.UUID == "" ||
				(header.Type != "user" && header.Type != "assistant") {
				return errors.New("invalid delegated transcript frame")
			}
			if agentID != "" && header.AgentID != agentID {
				continue
			}
			if offset > 0 {
				offset--
				continue
			}
			if err := visit(frame); err != nil {
				return err
			}
			emitted++
			if limit > 0 && emitted == limit {
				return nil
			}
		}
	}
	return nil
}
