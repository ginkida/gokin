package agent

import (
	"encoding/json"
	"fmt"
	"time"

	"gokin/internal/logging"
	"gokin/internal/skills"
	"gokin/internal/toolschema"

	"google.golang.org/genai"
)

// AgentState represents the serializable state of an agent.
type AgentState struct {
	ToolSchemas   *toolschema.Snapshot `json:"tool_schemas,omitempty"`
	Worktree      *agentWorktreeState  `json:"worktree,omitempty"`
	MessageOrigin *agentMessageOrigin  `json:"message_origin,omitempty"`

	ID            string              `json:"id"`
	Type          AgentType           `json:"type"`
	Model         string              `json:"model,omitempty"`
	Status        AgentStatus         `json:"status"`
	History       []SerializedContent `json:"history"`
	StartTime     time.Time           `json:"start_time"`
	EndTime       time.Time           `json:"end_time,omitempty"`
	MaxTurns      int                 `json:"max_turns"`
	TurnCount     int                 `json:"turn_count"`
	LastPrompt    string              `json:"last_prompt,omitempty"`
	ActivePlan    *PlanTree           `json:"active_plan,omitempty"`
	InvokedSkills []skills.Invocation `json:"invoked_skills,omitempty"`
}

type agentWorktreeState struct {
	Path        string `json:"path"`
	BaseCommit  string `json:"base_commit"`
	HookCreated bool   `json:"hook_created,omitempty"`
}

// SerializedContent represents a serializable conversation content.
type SerializedContent struct {
	Role  string           `json:"role"`
	Parts []SerializedPart `json:"parts"`
}

// SerializedPart represents a serializable content part.
type SerializedPart struct {
	Type         string          `json:"type"` // "text", "function_call", "function_response"
	Text         string          `json:"text,omitempty"`
	FunctionCall *SerializedFunc `json:"function_call,omitempty"`
	FunctionResp *SerializedFunc `json:"function_response,omitempty"`
}

// SerializedFunc represents a serializable function call or response.
type SerializedFunc struct {
	ID       string         `json:"id,omitempty"`
	Name     string         `json:"name"`
	Args     map[string]any `json:"args,omitempty"`
	Response map[string]any `json:"response,omitempty"`
}

// GetState returns the current state of the agent for serialization.
func (a *Agent) GetState() *AgentState {
	a.stateMu.RLock()
	defer a.stateMu.RUnlock()

	history := make([]SerializedContent, len(a.history))
	for i, content := range a.history {
		history[i] = serializeContent(content)
	}
	var invokedSkills []skills.Invocation
	if a.invokedSkills != nil {
		invokedSkills = a.invokedSkills.SnapshotNewestFirst()
	}
	var worktree *agentWorktreeState
	if a.worktreeState != nil {
		binding := *a.worktreeState
		worktree = &binding
	}
	var origin *agentMessageOrigin
	if a.messageOrigin.SessionID != "" {
		copy := a.messageOrigin
		origin = &copy
	}

	return &AgentState{
		ToolSchemas:   a.schemaProfile.Snapshot(),
		Worktree:      worktree,
		MessageOrigin: origin,
		ID:            a.ID,
		Type:          a.Type,
		Model:         a.Model,
		Status:        a.status,
		History:       history,
		StartTime:     a.startTime,
		EndTime:       a.endTime,
		MaxTurns:      a.maxTurns,
		TurnCount:     len(a.history) / 2, // Approximate turn count
		ActivePlan:    a.activePlan,
		InvokedSkills: invokedSkills,
	}
}

// RestoreHistory restores the conversation history from a saved state.
func (a *Agent) RestoreHistory(state *AgentState) error {
	if state == nil {
		return fmt.Errorf("cannot restore nil agent state")
	}

	profile, err := toolschema.Restore(state.ToolSchemas)
	if err != nil {
		return err
	}

	// Validate untrusted persisted skill snapshots in a temporary ledger. The
	// destination pointer is never replaced: the already-bound SkillTool keeps
	// observing this Agent's stable ledger across resume/checkpoint restore.
	validatedSkills := skills.NewInvocationLedger()
	skillValidationErr := validatedSkills.Restore(state.InvokedSkills)
	invokedSkills := validatedSkills.SnapshotNewestFirst()

	history := make([]*genai.Content, len(state.History))
	var historyErr error
	for i, sc := range state.History {
		content, err := deserializeContent(sc)
		if err != nil {
			historyErr = fmt.Errorf("restore history[%d]: %w", i, err)
			break
		}
		history[i] = content
	}
	// Active-skill snapshots are optional recovery metadata. Corruption fails
	// closed for those snapshots but must not abort an otherwise valid resume.
	if skillValidationErr != nil {
		logging.Warn("ignored invalid invoked-skill snapshots while restoring agent",
			"agent_id", a.ID, "error", skillValidationErr)
	}
	// Conversely, conversation history is authoritative. Do not partially
	// apply the optional ledger when the durable history itself cannot be
	// deserialized; leave the existing agent state and stable ledger untouched.
	if historyErr != nil {
		return historyErr
	}
	// Older states (and runs saved by versions that returned immediately on
	// cancellation) may end with a FunctionCall whose tool-result turn was
	// never committed. Strict providers reject that history on resume. Remove
	// only genuinely orphaned call/response parts while preserving any sibling
	// text and every complete pair.
	history = ensureToolPairConsistency(history)

	a.stateMu.Lock()
	if a.invokedSkills == nil {
		a.invokedSkills = skills.NewInvocationLedger()
	}
	// Even an invalid/over-cap persisted list replaces the old contents with
	// the validated subset (empty for a fail-closed payload), so stale skills
	// from a prior run can never bleed into the restored agent.
	skillReplaceErr := a.invokedSkills.Restore(invokedSkills)
	a.schemaProfile = profile
	a.history = history
	a.messageOrigin = agentMessageOrigin{}
	if state.MessageOrigin != nil {
		a.messageOrigin = *state.MessageOrigin
	}
	a.status = state.Status
	a.startTime = state.StartTime
	a.endTime = state.EndTime
	a.activePlan = state.ActivePlan
	a.stateMu.Unlock()

	if skillReplaceErr != nil {
		logging.Warn("failed to replace invoked-skill snapshots while restoring agent",
			"agent_id", a.ID, "error", skillReplaceErr)
	}
	return nil
}

// GetTurnCount returns the current turn count.
func (a *Agent) GetTurnCount() int {
	a.stateMu.RLock()
	defer a.stateMu.RUnlock()
	return len(a.history) / 2
}

// serializeContent converts a genai.Content to SerializedContent.
func serializeContent(content *genai.Content) SerializedContent {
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
	sp := SerializedPart{}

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

// deserializeContent converts a SerializedContent back to genai.Content.
func deserializeContent(sc SerializedContent) (*genai.Content, error) {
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
	switch sp.Type {
	case "text":
		text := sp.Text
		if text == "" {
			text = " " // Avoid empty text parts
		}
		return genai.NewPartFromText(text), nil
	case "function_call":
		if sp.FunctionCall == nil {
			return genai.NewPartFromText(" "), nil
		}
		return &genai.Part{
			FunctionCall: &genai.FunctionCall{
				ID:   sp.FunctionCall.ID,
				Name: sp.FunctionCall.Name,
				Args: sp.FunctionCall.Args,
			},
		}, nil
	case "function_response":
		if sp.FunctionResp == nil {
			return genai.NewPartFromText(" "), nil
		}
		part := genai.NewPartFromFunctionResponse(sp.FunctionResp.Name, sp.FunctionResp.Response)
		part.FunctionResponse.ID = sp.FunctionResp.ID
		return part, nil
	default:
		text := sp.Text
		if text == "" {
			text = " " // Avoid empty text parts
		}
		return genai.NewPartFromText(text), nil
	}
}

// MarshalJSON implements json.Marshaler for AgentState.
func (s *AgentState) MarshalJSON() ([]byte, error) {
	type Alias AgentState
	return json.Marshal(&struct {
		*Alias
	}{
		Alias: (*Alias)(s),
	})
}

// UnmarshalJSON implements json.Unmarshaler for AgentState.
func (s *AgentState) UnmarshalJSON(data []byte) error {
	type Alias AgentState
	aux := &struct {
		*Alias
	}{
		Alias: (*Alias)(s),
	}
	return json.Unmarshal(data, aux)
}
