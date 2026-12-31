package chat

import (
	"bytes"
	cryptorand "crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"gokin/internal/goals"
	"gokin/internal/skills"
	"gokin/internal/ssh"
	"gokin/internal/toolschema"

	"google.golang.org/genai"
)

// SessionState represents the serializable state of a session.
type SessionState struct {
	RunPolicy   *SessionRunPolicy    `json:"run_policy,omitempty"`
	SDKUsage    *SDKSessionUsage     `json:"sdk_usage,omitempty"`
	ToolSchemas *toolschema.Snapshot `json:"tool_schemas,omitempty"`

	ID                   string               `json:"id"`
	Title                string               `json:"title,omitempty"`
	Tag                  string               `json:"tag,omitempty"`
	StartTime            time.Time            `json:"start_time"`
	LastActive           time.Time            `json:"last_active"`
	WorkDir              string               `json:"work_dir,omitempty"`
	WorktreeRepositoryID string               `json:"worktree_repository_id,omitempty"`
	HookWorktree         *HookWorktreeBinding `json:"hook_worktree,omitempty"`
	ActiveWorktree       *ActiveWorktree      `json:"active_worktree,omitempty"`
	SSHWorkspace         *ssh.Workspace       `json:"ssh_workspace,omitempty"`
	// Provider tags the session with the provider identifier it was
	// built against (glm, deepseek, kimi, ollama). Added in
	// v0.71.4 — legacy sessions without this field are treated as
	// compatible on first load and re-tagged on next save. See
	// Session.Provider docstring for the cross-provider history
	// incompatibility this guards against.
	Provider          string                   `json:"provider,omitempty"`
	History           []SerializedContent      `json:"history"`
	HistoryWindows    []HistoryWindowArchive   `json:"history_windows,omitempty"`
	Goal              goals.State              `json:"goal,omitempty"`
	TokenCounts       []int                    `json:"token_counts,omitempty"`
	TotalTokens       int                      `json:"total_tokens"`
	Version           int64                    `json:"version"`
	Summary           string                   `json:"summary,omitempty"`
	Scratchpad        string                   `json:"scratchpad,omitempty"`
	WorkingMemory     string                   `json:"working_memory,omitempty"`
	SessionMemory     string                   `json:"session_memory,omitempty"`
	SystemInstruction string                   `json:"system_instruction,omitempty"`
	Branches          map[string]*SessionState `json:"branches,omitempty"`
	Checkpoints       map[string]int           `json:"checkpoints,omitempty"`
	// CheckpointRawIndices marks checkpoint indices that are measured against
	// history with Gokin's synthetic active-skill carry messages removed. The
	// per-entry marker preserves compatibility with legacy persisted indices.
	CheckpointRawIndices map[string]bool            `json:"checkpoint_raw_indices,omitempty"`
	ToolCheckpoints      []SerializedToolCheckpoint `json:"tool_checkpoints,omitempty"`
	// PendingRecoveries couples an interrupted automatic retry to the exact
	// request and checkpoint generation that produced it. Keeping this inside
	// the session snapshot (rather than the redacted workspace recovery report)
	// makes restart/session-switch recovery executable without ever applying a
	// previous turn's side-effect ledger to an unrelated new prompt.
	PendingRecoveries []SerializedPendingRecovery `json:"pending_recoveries,omitempty"`
	SDKTaskReports    []SerializedSDKTaskReport   `json:"sdk_task_reports,omitempty"`
	InvokedSkills     []skills.Invocation         `json:"invoked_skills,omitempty"`
	// CheckpointInvokedSkills makes /restore a true state rollback: workflows
	// activated after a named checkpoint must not remain active after history is
	// rewound. Missing in legacy states is intentionally treated as unknown.
	CheckpointInvokedSkills map[string][]skills.Invocation     `json:"checkpoint_invoked_skills,omitempty"`
	SkillHooks              []skills.HookActivation            `json:"skill_hooks,omitempty"`
	CheckpointSkillHooks    map[string][]skills.HookActivation `json:"checkpoint_skill_hooks,omitempty"`
}

// HasResumableContent reports whether there is conversation state or a user
// selection worth restoring, including an SSH workspace set before the first prompt.
func (s *SessionState) HasResumableContent() bool {
	return s != nil && (len(s.History) > 0 || len(s.SDKTaskReports) > 0 || s.SSHWorkspace != nil ||
		s.Goal.Current != nil && s.Goal.Current.Status == goals.Active)
}

// RelocateWorkspace prepares a snapshot for restore in another checkout.
func (s *SessionState) RelocateWorkspace(dir string) {
	s.WorkDir = dir
	s.WorktreeRepositoryID = ""
	s.HookWorktree = nil
	s.ActiveWorktree = nil
	s.SSHWorkspace = nil
	s.ToolCheckpoints = nil
	s.PendingRecoveries = nil
	s.SDKTaskReports = nil
	s.Branches = nil
}

// SerializedToolCheckpoint is the persisted form of a tool checkpoint entry.
type SerializedToolCheckpoint struct {
	CallID    string                `json:"call_id"`
	ToolName  string                `json:"tool_name"`
	Args      map[string]any        `json:"args,omitempty"`
	Result    string                `json:"result,omitempty"` // Legacy content-only replay payload.
	ResultV2  *SerializedToolResult `json:"result_v2,omitempty"`
	Signature string                `json:"signature"`
	// OutcomeSignature binds the exact replay result (including policy metadata)
	// to this call identity and canonical arguments. Signature alone covers only
	// ToolName+Args and cannot detect a corrupted ResultV2.
	OutcomeSignature string    `json:"outcome_signature,omitempty"`
	Timestamp        time.Time `json:"timestamp"`
}

// SerializedToolResult preserves the model-visible outcome of a completed
// side-effecting tool call. The legacy Result string omitted Success/Error and
// therefore restored successful writes as failures, encouraging duplicates.
// Data is kept as validated JSON so chat does not depend on the tools package.
type SerializedToolResult struct {
	Success        bool                   `json:"success"`
	Content        string                 `json:"content,omitempty"`
	Error          string                 `json:"error,omitempty"`
	Data           json.RawMessage        `json:"data,omitempty"`
	DataPresent    bool                   `json:"data_present,omitempty"`
	PolicyBlock    *SerializedPolicyBlock `json:"policy_block,omitempty"`
	HookStopReason string                 `json:"hook_stop_reason,omitempty"`
}

// SerializedPolicyBlock preserves authorization/safety refusal metadata across
// a durable tool replay. It intentionally lives in chat so session decoding
// does not depend on the tools package.
type SerializedPolicyBlock struct {
	Kind   string `json:"kind"`
	Reason string `json:"reason"`
}

const (
	PendingRecoveryScheduled = "scheduled"
	PendingRecoveryClaimed   = "claimed"
)

// SerializedPendingRecovery is a durable, session-scoped automatic retry.
// Checkpoints are embedded instead of referenced through ToolCheckpoints: an
// intervening user turn is allowed to reset the live executor journal while a
// delayed retry waits, but must not change that retry's replay generation.
type SerializedPendingRecovery struct {
	ID                  string                     `json:"id"`
	SessionID           string                     `json:"session_id"`
	Message             string                     `json:"message"`
	UserMessage         string                     `json:"user_message,omitempty"`
	Checkpoints         []SerializedToolCheckpoint `json:"checkpoints,omitempty"`
	Kind                string                     `json:"kind"`
	Attempt             int                        `json:"attempt"`
	RateLimitAttempts   int                        `json:"rate_limit_attempts,omitempty"`
	AutoResumeAttempts  int                        `json:"auto_resume_attempts,omitempty"`
	NotBefore           time.Time                  `json:"not_before"`
	State               string                     `json:"state"`
	CreatedAt           time.Time                  `json:"created_at"`
	GenerationSignature string                     `json:"generation_signature,omitempty"`
}

// PendingRecoveryGenerationSignature binds the complete ordered replay
// generation and its request/budget/lifecycle identity. Per-checkpoint outcome
// signatures cannot detect a deleted checkpoint or changed request envelope.
func PendingRecoveryGenerationSignature(recovery SerializedPendingRecovery) string {
	payload := struct {
		Version            string                     `json:"version"`
		ID                 string                     `json:"id"`
		SessionID          string                     `json:"session_id"`
		Message            string                     `json:"message"`
		UserMessage        string                     `json:"user_message,omitempty"`
		Checkpoints        []SerializedToolCheckpoint `json:"checkpoints"`
		Kind               string                     `json:"kind"`
		Attempt            int                        `json:"attempt"`
		RateLimitAttempts  int                        `json:"rate_limit_attempts"`
		AutoResumeAttempts int                        `json:"auto_resume_attempts"`
		NotBefore          time.Time                  `json:"not_before"`
		State              string                     `json:"state"`
		CreatedAt          time.Time                  `json:"created_at"`
	}{
		Version: "gokin-pending-recovery-v1",
		ID:      recovery.ID, SessionID: recovery.SessionID,
		Message: recovery.Message, UserMessage: recovery.UserMessage,
		Checkpoints: recovery.Checkpoints, Kind: recovery.Kind, Attempt: recovery.Attempt,
		RateLimitAttempts:  recovery.RateLimitAttempts,
		AutoResumeAttempts: recovery.AutoResumeAttempts,
		NotBefore:          recovery.NotBefore, State: recovery.State, CreatedAt: recovery.CreatedAt,
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

// SerializedContent represents a serializable conversation content.
type SerializedContent struct {
	Role            string                     `json:"role"`
	Parts           []SerializedPart           `json:"parts"`
	SDKIdentity     *TranscriptMessageIdentity `json:"sdk_identity,omitempty"`
	SDKResultFrames []TranscriptResultFrame    `json:"sdk_result_frames,omitempty"`
}

// TranscriptMessageIdentity binds an SDK message UUID to its original session.
type TranscriptMessageIdentity struct {
	SessionID string `json:"session_id"`
	UUID      string `json:"uuid"`
	Aborted   bool   `json:"aborted,omitempty"`
}

// TranscriptResultFrame identifies one SDK user frame within a native tool
// result message. EndPart is the exclusive end of that frame in Parts.
type TranscriptResultFrame struct {
	TranscriptMessageIdentity
	EndPart int `json:"end_part"`
}

// SerializedPart represents a serializable content part.
type SerializedPart struct {
	Type             string          `json:"type"` // "text", "function_call", "function_response", "structured"
	Text             string          `json:"text,omitempty"`
	FunctionCall     *SerializedFunc `json:"function_call,omitempty"`
	FunctionResp     *SerializedFunc `json:"function_response,omitempty"`
	Thought          bool            `json:"thought,omitempty"`
	ThoughtSignature []byte          `json:"thought_signature,omitempty"`
	// Structured preserves multimodal/code payloads and their metadata using
	// the SDK schema. Treating an image as empty text loses it during resume,
	// rewind and any compaction that round-trips the retained context.
	Structured *genai.Part `json:"structured,omitempty"`
}

// SerializedFunc represents a serializable function call or response.
type SerializedFunc struct {
	ID       string         `json:"id,omitempty"`
	Name     string         `json:"name"`
	Args     map[string]any `json:"args,omitempty"`
	Response map[string]any `json:"response,omitempty"`
}

// SessionInfo provides summary info about a saved session.
type SessionInfo struct {
	ID           string    `json:"id"`
	Title        string    `json:"title,omitempty"`
	Tag          string    `json:"tag,omitempty"`
	StartTime    time.Time `json:"start_time"`
	LastActive   time.Time `json:"last_active"`
	Summary      string    `json:"summary"`
	MessageCount int       `json:"message_count"`
	WorkDir      string    `json:"work_dir,omitempty"`
}

// SerializeContent converts a genai.Content to SerializedContent.
func SerializeContent(content *genai.Content) SerializedContent {
	parts := make([]SerializedPart, len(content.Parts))
	for i, part := range content.Parts {
		parts[i] = serializePart(part)
	}

	return SerializedContent{
		Role:  string(content.Role),
		Parts: parts,
	}
}

// serializePart converts a genai.Part to SerializedPart.
func serializePart(part *genai.Part) SerializedPart {
	sp := SerializedPart{
		Thought:          part.Thought,
		ThoughtSignature: part.ThoughtSignature,
	}
	if part.InlineData != nil || part.FileData != nil || part.ExecutableCode != nil || part.CodeExecutionResult != nil || part.VideoMetadata != nil || part.MediaResolution != nil {
		sp.Type = "structured"
		sp.Structured = cloneStructuredPart(part)
		return sp
	}

	if part.FunctionCall != nil {
		sp.Type = "function_call"
		sp.FunctionCall = &SerializedFunc{
			ID:   part.FunctionCall.ID,
			Name: part.FunctionCall.Name,
			Args: part.FunctionCall.Args,
		}
		return sp
	}

	if part.FunctionResponse != nil {
		sp.Type = "function_response"
		sp.FunctionResp = &SerializedFunc{
			ID:       part.FunctionResponse.ID,
			Name:     part.FunctionResponse.Name,
			Response: part.FunctionResponse.Response,
		}
		return sp
	}

	// Default to text (even if empty, use space to avoid API errors)
	sp.Type = "text"
	if part.Text != "" {
		sp.Text = part.Text
	} else {
		sp.Text = " "
	}
	return sp
}

// DeserializeContent converts a SerializedContent back to genai.Content.
func DeserializeContent(sc SerializedContent) (*genai.Content, error) {
	parts := make([]*genai.Part, len(sc.Parts))
	for i, sp := range sc.Parts {
		part, err := deserializePart(sp)
		if err != nil {
			return nil, err
		}
		parts[i] = part
	}

	return &genai.Content{
		Role:  sc.Role,
		Parts: parts,
	}, nil
}

// deserializePart converts a SerializedPart back to genai.Part.
func deserializePart(sp SerializedPart) (*genai.Part, error) {
	var part *genai.Part

	switch sp.Type {
	case "structured":
		if sp.Structured == nil {
			return nil, fmt.Errorf("missing structured message part")
		}
		part = cloneStructuredPart(sp.Structured)
	case "text":
		text := sp.Text
		if text == "" {
			text = " " // Avoid empty text parts
		}
		part = genai.NewPartFromText(text)
	case "function_call":
		if sp.FunctionCall == nil {
			part = genai.NewPartFromText(" ")
		} else {
			part = &genai.Part{
				FunctionCall: &genai.FunctionCall{
					ID:   sp.FunctionCall.ID,
					Name: sp.FunctionCall.Name,
					Args: sp.FunctionCall.Args,
				},
			}
		}
	case "function_response":
		if sp.FunctionResp == nil {
			part = genai.NewPartFromText(" ")
		} else {
			part = genai.NewPartFromFunctionResponse(sp.FunctionResp.Name, sp.FunctionResp.Response)
			part.FunctionResponse.ID = sp.FunctionResp.ID
		}
	default:
		text := sp.Text
		if text == "" {
			text = " " // Avoid empty text parts
		}
		part = genai.NewPartFromText(text)
	}

	// Restore Thought and ThoughtSignature for Gemini 3 compatibility
	part.Thought = sp.Thought
	part.ThoughtSignature = sp.ThoughtSignature

	return part, nil
}

func cloneStructuredPart(part *genai.Part) *genai.Part {
	cloned := *part
	cloned.ThoughtSignature = append([]byte(nil), part.ThoughtSignature...)
	if part.InlineData != nil {
		blob := *part.InlineData
		blob.Data = append([]byte(nil), blob.Data...)
		cloned.InlineData = &blob
	}
	if part.FileData != nil {
		file := *part.FileData
		cloned.FileData = &file
	}
	if part.ExecutableCode != nil {
		code := *part.ExecutableCode
		cloned.ExecutableCode = &code
	}
	if part.CodeExecutionResult != nil {
		result := *part.CodeExecutionResult
		cloned.CodeExecutionResult = &result
	}
	if part.VideoMetadata != nil {
		metadata := *part.VideoMetadata
		if metadata.FPS != nil {
			fps := *metadata.FPS
			metadata.FPS = &fps
		}
		cloned.VideoMetadata = &metadata
	}
	if part.MediaResolution != nil {
		resolution := *part.MediaResolution
		if resolution.NumTokens != nil {
			tokens := *resolution.NumTokens
			resolution.NumTokens = &tokens
		}
		cloned.MediaResolution = &resolution
	}
	return &cloned
}

// MarshalJSON implements json.Marshaler for SessionState.
func (s *SessionState) MarshalJSON() ([]byte, error) {
	type Alias SessionState
	return json.Marshal(&struct {
		*Alias
	}{
		Alias: (*Alias)(s),
	})
}

// UnmarshalJSON implements json.Unmarshaler for SessionState.
func (s *SessionState) UnmarshalJSON(data []byte) error {
	type Alias SessionState
	aux := &struct {
		*Alias
	}{
		Alias: (*Alias)(s),
	}
	// Tool arguments and function responses are map[string]any. The default
	// json.Unmarshal path converts every number to float64, silently rounding
	// identifiers above 2^53. Apart from corrupting the model-visible value,
	// that changes durable recovery signatures after an otherwise clean
	// restart. Preserve the original decimal token until a consumer explicitly
	// chooses a numeric representation.
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	return decoder.Decode(aux)
}

// fixEmptyToolIDs assigns matching IDs to FunctionCall/FunctionResponse pairs
// that were serialized without IDs (legacy sessions).
// It pairs them positionally: assistant Content[i] with FunctionCall parts
// matches user Content[i+1] with FunctionResponse parts.
func fixEmptyToolIDs(history []*genai.Content) {
	for i := 0; i < len(history)-1; i++ {
		cur := history[i]
		next := history[i+1]

		if cur.Role != genai.RoleModel || next.Role != genai.RoleUser {
			continue
		}

		// Collect FunctionCall parts with empty IDs
		var calls []*genai.FunctionCall
		for _, p := range cur.Parts {
			if p.FunctionCall != nil && p.FunctionCall.ID == "" {
				calls = append(calls, p.FunctionCall)
			}
		}
		if len(calls) == 0 {
			continue
		}

		// Collect FunctionResponse parts with empty IDs
		var responses []*genai.FunctionResponse
		for _, p := range next.Parts {
			if p.FunctionResponse != nil && p.FunctionResponse.ID == "" {
				responses = append(responses, p.FunctionResponse)
			}
		}

		// Assign matching IDs positionally
		for j, fc := range calls {
			id := generateToolID()
			fc.ID = id
			if j < len(responses) {
				responses[j].ID = id
			}
		}
	}
}

// generateToolID creates a unique ID for tool calls.
func generateToolID() string {
	b := make([]byte, 12)
	if _, err := cryptorand.Read(b); err != nil {
		return fmt.Sprintf("toolu_%d", time.Now().UnixNano())
	}
	return "toolu_" + hex.EncodeToString(b)
}

// GenerateSummary creates a brief summary of the session based on messages.
func (s *SessionState) GenerateSummary() string {
	if title := strings.Join(strings.Fields(s.Title), " "); title != "" {
		if runes := []rune(title); len(runes) > 100 {
			return string(runes[:97]) + "..."
		}
		return title
	}
	if len(s.History) == 0 {
		return ""
	}

	// The system instruction is stored separately from History, so the first
	// real user message is normally at index zero. Ignore only Gokin's strictly
	// parsed internal active-skill carry message and non-conversational parts.
	for _, content := range s.History {
		if content.Role != "user" || isSerializedSkillCarry(content) {
			continue
		}
		for _, part := range content.Parts {
			if part.Type != "text" || strings.TrimSpace(part.Text) == "" {
				continue
			}
			text := part.Text
			if runes := []rune(text); len(runes) > 100 {
				return string(runes[:97]) + "..."
			}
			return text
		}
	}

	return ""
}

func isSerializedSkillCarry(content SerializedContent) bool {
	if content.Role != "user" || len(content.Parts) != 1 {
		return false
	}
	part := content.Parts[0]
	return part.Type == "text" && !part.Thought && len(part.ThoughtSignature) == 0 &&
		skills.IsSyntheticCarryText(part.Text)
}
