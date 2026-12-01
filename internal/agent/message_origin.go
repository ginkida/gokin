package agent

import (
	"context"
	"strings"

	"gokin/internal/client"
	"gokin/internal/hooks"
)

// agentMessageOrigin ties an SDK conversation to the original launch call.
// A later task invocation can resume the agent without changing that origin.
type agentMessageOrigin struct {
	SessionID   string `json:"session_id"`
	ToolUseID   string `json:"tool_use_id"`
	ParentAgent string `json:"parent_agent_id,omitempty"`
}

func (a *Agent) withMessageOrigin(ctx context.Context, info hooks.RuntimeInfo) context.Context {
	origin := agentMessageOrigin{SessionID: info.SessionID, ToolUseID: info.ToolUseID, ParentAgent: client.ObservedAgentID(ctx)}
	a.stateMu.Lock()
	if origin.SessionID != "" && a.messageOrigin.SessionID == origin.SessionID && a.messageOrigin.ToolUseID != "" {
		origin = a.messageOrigin
	} else if origin.SessionID != "" && origin.ToolUseID != "" {
		a.messageOrigin = origin
	}
	a.stateMu.Unlock()
	return client.ContextWithMessageParent(ctx, a.ID, origin.ToolUseID, origin.ParentAgent)
}

func (a *Agent) retainInterruptedResponse(ctx context.Context, response *client.Response, output *strings.Builder) {
	content := client.InterruptedAssistantContent(response)
	if content == nil {
		return
	}
	a.stateMu.Lock()
	a.history = append(a.history, content)
	a.stateMu.Unlock()
	output.WriteString(content.Parts[0].Text)
	client.ObserveAbortedMessage(ctx, content, a.client.GetModel(), response)
}
