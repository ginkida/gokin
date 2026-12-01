package chat

import (
	"slices"

	"google.golang.org/genai"
)

type transcriptMessageBindings struct {
	identity *TranscriptMessageIdentity
	results  []TranscriptResultFrame
}

func (s *Session) BindMessageUUID(sessionID string, message *genai.Content, uuid string) {
	s.bindTranscriptUUID(sessionID, message, uuid, 0, false)
}

func (s *Session) BindAbortedMessageUUID(sessionID string, message *genai.Content, uuid string) {
	s.bindTranscriptUUID(sessionID, message, uuid, 0, true)
}

func (s *Session) BindResultFrameUUID(sessionID string, message *genai.Content, uuid string, endPart int) {
	if message == nil || endPart <= 0 || endPart > len(message.Parts) {
		return
	}
	s.bindTranscriptUUID(sessionID, message, uuid, endPart, false)
}

func (s *Session) bindTranscriptUUID(sessionID string, message *genai.Content, uuid string, endPart int, aborted bool) {
	if message == nil || uuid == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ID != sessionID {
		return
	}
	if s.transcriptUUIDs == nil {
		s.transcriptUUIDs = make(map[*genai.Content]transcriptMessageBindings)
	}
	bindings := s.transcriptUUIDs[message]
	id := TranscriptMessageIdentity{SessionID: sessionID, UUID: uuid, Aborted: aborted}
	if endPart == 0 {
		bindings.identity = &id
	} else if len(bindings.results) == 0 || bindings.results[len(bindings.results)-1].EndPart < endPart {
		bindings.results = append(bindings.results, TranscriptResultFrame{TranscriptMessageIdentity: id, EndPart: endPart})
	}
	s.transcriptUUIDs[message] = bindings
}

func (s *Session) PruneMessageUUIDs() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.transcriptUUIDs) == 0 {
		return
	}
	kept := make(map[*genai.Content]transcriptMessageBindings)
	for _, content := range s.History {
		if id, ok := s.transcriptUUIDs[content]; ok {
			kept[content] = id
		}
	}
	s.transcriptUUIDs = kept
}

// SerializeTranscript captures the SDK identities of retained content objects.
func (s *Session) SerializeTranscript(history []*genai.Content) []SerializedContent {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.serializeTranscriptLocked(history)
}

func (s *Session) serializeTranscriptLocked(history []*genai.Content) []SerializedContent {
	serialized := serializeWindowHistory(history)
	for i, content := range history {
		bindings := s.transcriptUUIDs[content]
		serialized[i].SDKIdentity = cloneTranscriptIdentity(bindings.identity)
		serialized[i].SDKResultFrames = slices.Clone(bindings.results)
	}
	return serialized
}

func cloneTranscriptIdentity(identity *TranscriptMessageIdentity) *TranscriptMessageIdentity {
	if identity == nil {
		return nil
	}
	cloned := *identity
	return &cloned
}

func transcriptUUIDsFromState(history []*genai.Content, state []SerializedContent) map[*genai.Content]transcriptMessageBindings {
	var ids map[*genai.Content]transcriptMessageBindings
	for i, message := range state {
		if message.SDKIdentity == nil && len(message.SDKResultFrames) == 0 {
			continue
		}
		if ids == nil {
			ids = make(map[*genai.Content]transcriptMessageBindings)
		}
		ids[history[i]] = transcriptMessageBindings{
			identity: cloneTranscriptIdentity(message.SDKIdentity), results: slices.Clone(message.SDKResultFrames),
		}
	}
	return ids
}

// ApplyArchivedHistory preserves serialized message identities across compaction,
// when restored content objects have different pointers from the live window.
func (s *Session) ApplyArchivedHistory(history []SerializedContent, version int64, carryAt int) ([]*genai.Content, bool, error) {
	contents := make([]*genai.Content, len(history))
	for i, item := range history {
		content, err := DeserializeContent(item)
		if err != nil {
			return nil, false, err
		}
		contents[i] = content
	}
	ids := transcriptUUIDsFromState(contents, history)
	if ids == nil {
		ids = make(map[*genai.Content]transcriptMessageBindings)
	}
	committed, ok := s.setHistoryIfVersionWithSkillCarry(contents, version, carryAt, ids)
	return committed, ok, nil
}
