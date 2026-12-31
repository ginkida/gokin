package client

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"google.golang.org/genai"

	"gokin/internal/logging"
)

// MessageEvent observes actual model streams and committed conversation turns.
// It is independent of UI text, which may also contain retry/status messages.
type MessageEvent struct {
	Kind, ID, Model, Provider, AgentID, ParentToolUseID string
	ParentAgentID                                       string
	ToolName                                            string
	SubagentType                                        string
	SubagentRetry                                       *SubagentRetry
	Text                                                string
	Content                                             *genai.Content
	Response                                            *Response
	ToolResult                                          json.RawMessage
	Duration                                            time.Duration
	Err                                                 error
	Batch                                               *MessageBatch
}

// ObserveToolResult publishes host metadata without adding it to model history.
func ObserveToolResult(ctx context.Context, callID string, result json.RawMessage) {
	if callID == "" || len(result) == 0 {
		return
	}
	observer, _ := ctx.Value(messageObserverKey{}).(messageObserver)
	observer.emit(MessageEvent{Kind: "tool_result_metadata", ID: callID, ToolResult: result})
}

type messageObserverKey struct{}
type messageRoundKey struct{}
type messageObserver struct {
	observe                          func(MessageEvent)
	agentID, parentID, parentAgentID string
	depth                            int
	batch                            *MessageBatch
	usageOnly                        bool
}
type messageRound struct {
	id, model string
	started   time.Time
	observer  messageObserver
}

func ContextWithMessageObserver(ctx context.Context, observe func(MessageEvent)) context.Context {
	return context.WithValue(ctx, messageObserverKey{}, messageObserver{observe: observe})
}

// ContextWithUsageObserver installs accounting when a streaming observer does
// not already own the invocation. It leaves model messages and IDs untouched.
func ContextWithUsageObserver(ctx context.Context, observe func(MessageEvent)) (context.Context, bool) {
	observer, _ := ctx.Value(messageObserverKey{}).(messageObserver)
	if observer.observe != nil {
		return ctx, false
	}
	return context.WithValue(ctx, messageObserverKey{}, messageObserver{observe: observe, usageOnly: true}), true
}

// MessageBatch groups conversation frames from a slash-command fork. A nested
// background agent may keep the observer and publish after the batch ends.
type MessageBatch struct{ closed atomic.Bool }

func (b *MessageBatch) Closed() bool { return b.closed.Load() }

// BeginMessageBatch marks conversation events until the returned function runs.
func BeginMessageBatch(ctx context.Context) (context.Context, func()) {
	observer, _ := ctx.Value(messageObserverKey{}).(messageObserver)
	if observer.observe == nil || observer.usageOnly || observer.batch != nil {
		return ctx, func() {}
	}
	observer.batch = &MessageBatch{}
	return context.WithValue(ctx, messageObserverKey{}, observer), func() {
		if observer.batch.closed.CompareAndSwap(false, true) {
			observer.emit(MessageEvent{Kind: "message_batch_end"})
		}
	}
}

func ObservedAgentID(ctx context.Context) string {
	binding, _ := ctx.Value(messageObserverKey{}).(messageObserver)
	return binding.agentID
}

func ObservedAgentDepth(ctx context.Context) int {
	binding, _ := ctx.Value(messageObserverKey{}).(messageObserver)
	return binding.depth
}

func ContextWithMessageParent(ctx context.Context, agentID, parentToolUseID, parentAgentID string) context.Context {
	binding, _ := ctx.Value(messageObserverKey{}).(messageObserver)
	if binding.agentID != agentID {
		binding.parentAgentID = parentAgentID
		binding.agentID, binding.parentID = agentID, parentToolUseID
		binding.depth++
	}
	return context.WithValue(ctx, messageObserverKey{}, binding)
}

func (observer messageObserver) emit(event MessageEvent) {
	if observer.observe == nil || observer.usageOnly && event.Kind != "end" && event.Kind != "auxiliary_usage" {
		return
	}
	event.AgentID, event.ParentToolUseID = observer.agentID, observer.parentID
	event.ParentAgentID = observer.parentAgentID
	event.Batch = observer.batch
	defer func() {
		if recover() != nil {
			logging.Warn("conversation message observer panicked")
		}
	}()
	observer.observe(event)
}

func BeginObservedMessage(ctx context.Context, request Client) (context.Context, func(*Response, error)) {
	observer, _ := ctx.Value(messageObserverKey{}).(messageObserver)
	if observer.observe == nil {
		return ctx, func(*Response, error) {}
	}
	if observer.usageOnly {
		started := time.Now()
		return ctx, func(response *Response, err error) {
			observer.emit(MessageEvent{Kind: "end", Model: request.GetModel(),
				Provider: observedProvider(request), Response: response, Duration: time.Since(started), Err: err})
		}
	}
	round := &messageRound{id: "msg_" + uuid.NewString(), model: request.GetModel(), started: time.Now(), observer: observer}
	observer.emit(MessageEvent{Kind: "start", ID: round.id, Model: round.model})
	return context.WithValue(ctx, messageRoundKey{}, round), func(response *Response, err error) {
		if response != nil {
			response.MessageID = round.id
			ensureObservedToolIDs(response.FunctionCalls)
		}
		observer.emit(MessageEvent{Kind: "end", ID: round.id, Model: request.GetModel(),
			Provider: observedProvider(request), Response: response, Duration: time.Since(round.started), Err: err})
	}
}

func observedProvider(request Client) string {
	if identified, ok := request.(ProviderIdentity); ok {
		return identified.GetProvider()
	}
	return ""
}

// ObserveAuxiliaryUsage reports a model request that is not part of the
// conversation, so usage accounting sees it without publishing its text.
func ObserveAuxiliaryUsage(ctx context.Context, request Client, response *Response) {
	observer, _ := ctx.Value(messageObserverKey{}).(messageObserver)
	if observer.observe != nil {
		observer.emit(MessageEvent{Kind: "auxiliary_usage", Model: request.GetModel(),
			Provider: observedProvider(request), Response: response})
	}
}

func observeMessageText(ctx context.Context, text string) {
	if round, _ := ctx.Value(messageRoundKey{}).(*messageRound); round != nil {
		round.observer.emit(MessageEvent{Kind: "delta", ID: round.id, Model: round.model, Text: text})
	}
}

func ObserveConversationMessage(ctx context.Context, content *genai.Content, model string, response *Response) {
	observeConversationContent(ctx, "content", content, model, response)
}

// ObserveSubagentPrompt publishes the submitted input of an accepted delegation.
func ObserveSubagentPrompt(ctx context.Context, prompt string) {
	observer, _ := ctx.Value(messageObserverKey{}).(messageObserver)
	if observer.observe != nil && !observer.usageOnly && observer.agentID != "" && observer.parentID != "" && ctx.Err() == nil {
		observeConversationContent(ctx, "subagent_prompt", genai.NewContentFromText(prompt, genai.RoleUser), "", nil)
	}
}

// ObserveAbortedMessage reports the exact assistant content retained after an
// interrupted round. It carries no unexecuted tool calls.
func ObserveAbortedMessage(ctx context.Context, content *genai.Content, model string, response *Response) {
	observeConversationContent(ctx, "aborted_content", content, model, response)
}

func observeConversationContent(ctx context.Context, kind string, content *genai.Content, model string, response *Response) {
	observer, _ := ctx.Value(messageObserverKey{}).(messageObserver)
	if observer.observe == nil || observer.usageOnly {
		return
	}
	if response != nil {
		ensureObservedToolIDs(response.FunctionCalls)
	}
	if content != nil {
		for _, part := range content.Parts {
			if part != nil && part.FunctionCall != nil {
				ensureObservedToolIDs([]*genai.FunctionCall{part.FunctionCall})
			}
		}
	}
	id := ""
	if response != nil {
		id = response.MessageID
	}
	if id == "" {
		id = "msg_" + uuid.NewString()
	}
	observer.emit(MessageEvent{Kind: kind, ID: id, Model: model, Content: content, Response: response})
}

// Providers without native call IDs still need stable call/result correlation.
// Assign before execution and only when a message observer is installed.
func ensureObservedToolIDs(calls []*genai.FunctionCall) {
	for _, call := range calls {
		if call != nil && call.ID == "" {
			call.ID = "toolu_" + uuid.NewString()
		}
	}
}
