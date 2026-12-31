package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"google.golang.org/genai"

	"gokin/internal/config"
	"gokin/internal/format"
	"gokin/internal/toolschema"
)

// Tool defines the interface for all tools.
type Tool interface {
	// Name returns the unique name of the tool.
	Name() string

	// Description returns a human-readable description.
	Description() string

	// Declaration returns the Gemini function declaration for this tool.
	Declaration() *genai.FunctionDeclaration

	// Execute runs the tool with the given arguments.
	Execute(ctx context.Context, args map[string]any) (ToolResult, error)

	// Validate validates the arguments before execution.
	Validate(args map[string]any) error
}

// ToolRequester is an interface for components that can add tools dynamically.
// Implemented by agent.Agent.
type ToolRequester interface {
	RequestTool(name string) error
}

// Messenger is an interface for inter-agent communication.
type Messenger interface {
	SendMessage(msgType string, toRole string, content string, data map[string]any) (string, error)
	ReceiveResponse(ctx context.Context, messageID string) (string, error)
}

// MultimodalPart represents binary data (image, etc.) to be sent to the LLM
// alongside the text response for visual analysis.
type MultimodalPart struct {
	MimeType string
	Data     []byte
}

// PolicyBlockKind identifies the policy boundary that refused a tool call.
// It is deliberately separate from Error: callers such as headless runners
// must be able to distinguish a fail-closed authorization outcome from an
// ordinary tool failure without parsing human-facing error strings.
type PolicyBlockKind string

const (
	PolicyBlockPermission PolicyBlockKind = "permission"
	PolicyBlockSafety     PolicyBlockKind = "safety"
	PolicyBlockHook       PolicyBlockKind = "hook"
	PolicyBlockPlan       PolicyBlockKind = "plan"
)

// PolicyBlock describes a tool call that did not cross a policy boundary.
// It is runtime metadata only: ToolResult.ToMap still exposes the actionable
// Error to the model and does not add protocol fields providers may reject.
type PolicyBlock struct {
	// Terminal distinguishes invocation/schema ceilings from recoverable permission denials.
	Terminal bool `json:"terminal,omitempty"`
	// Recoverable keeps authorization refusals out of automatic error repair without failing the turn.
	Recoverable bool            `json:"recoverable,omitempty"`
	Kind        PolicyBlockKind `json:"kind"`
	Reason      string          `json:"reason"`
}

// ToolResult represents the result of a tool execution.
type ToolResult struct {
	accessedFile string
	workDir      string
	// completedBashProcess distinguishes a real shell exit from a refusal
	// before the shell ran. It is private execution provenance.
	completedBashProcess bool
	detachedBashProcess  bool
	// commandPhase tells the final outcome of a command which outlives its
	// call from the results published before it.
	commandPhase commandPhase
	// startGeneration is the verification generation when an observed command
	// was launched.
	startGeneration int
	startObserved   bool
	// mutation is runtime provenance captured before result redaction and
	// compaction. It is immutable and never exposed by ToMap or JSON encoding.
	mutation *goMutationSnapshot
	// completeToolSchema is set only after discovery bounds complete schemas.
	// Hook context and notifications may subsequently enlarge the delivery.
	completeToolSchema bool

	// Content is the main result content (usually text).
	Content string

	// Data contains structured data if applicable.
	Data any

	// Error contains an error message if the tool failed.
	Error string

	// Success indicates if the tool executed successfully.
	Success bool
	// VerificationSkipped distinguishes a successful no-op from a real check.
	VerificationSkipped bool
	// TimedOut distinguishes an inner tool deadline from a failed assertion.
	TimedOut bool `json:"-"`

	// Execution metadata for user awareness
	ExecutionSummary *ExecutionSummary // Summary of what was done
	SafetyLevel      SafetyLevel       // Risk level of the operation
	Duration         string            // Human-readable duration

	// MultimodalParts contains binary data (images) for LLM visual analysis.
	// These are sent as separate inline data parts, not serialized in ToMap().
	MultimodalParts []*MultimodalPart

	// PolicyBlock is set when the tool itself was not allowed to execute (or a
	// plan was not allowed to proceed). It is intentionally not serialized to
	// the model; execution observers use it for reliable process status.
	PolicyBlock *PolicyBlock
	// HookUpdatedInput is internal execution provenance; ToMap never exposes it.
	HookUpdatedInput map[string]any
	// HostToolResponse stays outside model serialization. HookToolResponse
	// is the content seen by PostToolUse, without the transport envelope.
	HostToolResponse      json.RawMessage `json:"-"`
	HookToolResponse      json.RawMessage `json:"-"`
	HookUpdatedToolOutput json.RawMessage `json:"-"`
	// HookStopReason is trusted execution control, separate from arbitrary tool Data.
	HookStopReason string
	HookStopKind   string
}

type commandPhase uint8

const (
	commandReturned      commandPhase = iota // the call itself carries the outcome
	commandRunning                           // no outcome yet
	commandFinishedLater                     // the outcome arrived after the call
)

// StillRunning reports a successful start, which says nothing about how the
// command will end.
func (r ToolResult) StillRunning() bool { return r.commandPhase == commandRunning }

// WorkDir identifies the executor's workspace at the time of the call.
func (r ToolResult) WorkDir() string { return r.workDir }

// NewSuccessResult creates a successful tool result.
func NewSuccessResult(content string) ToolResult {
	return ToolResult{
		Content: content,
		Success: true,
	}
}

func (r ToolResult) HasCompleteToolSchema() bool { return r.completeToolSchema && r.Success }

// NewSuccessResultWithData creates a successful tool result with additional data.
func NewSuccessResultWithData(content string, data any) ToolResult {
	return ToolResult{
		Content: content,
		Data:    data,
		Success: true,
	}
}

// NewErrorResult creates a failed tool result.
func NewErrorResult(errMsg string) ToolResult {
	return ToolResult{
		Error:   errMsg,
		Success: false,
	}
}

func newTimeoutResult(message string) ToolResult {
	return ToolResult{TimedOut: true, Error: message}
}

// NewPolicyBlockedResult creates a failed result carrying machine-readable
// policy metadata in addition to the human-facing error.
func NewPolicyBlockedResult(kind PolicyBlockKind, reason string) ToolResult {
	result := NewErrorResult(reason)
	return WithPolicyBlock(result, kind, reason)
}

// WithPolicyBlock annotates an existing result. This also supports policy
// decisions represented as successful tool protocol exchanges (for example,
// a user rejecting a proposed plan): the tool ran, but the requested work was
// intentionally not authorized to continue.
func WithPolicyBlock(result ToolResult, kind PolicyBlockKind, reason string) ToolResult {
	result.PolicyBlock = &PolicyBlock{Kind: kind, Reason: reason}
	return result
}

// NewErrorResultWithContext creates a failed tool result with file context.
// The context is included so the model can retry without a separate read call.
func NewErrorResultWithContext(errMsg string, fileContext string) ToolResult {
	return ToolResult{
		Error:   errMsg,
		Content: fileContext,
		Success: false,
	}
}

// ToMap converts the result to a map for Gemini function response.
// Ordinary content is capped at DefaultToolResultMaxChars. Bounded discovery
// remains complete after hook/notification enrichment.
func (r ToolResult) ToMap() map[string]any {
	result := make(map[string]any)

	if r.Success {
		result["success"] = true
		if r.Content != "" {
			if r.HasCompleteToolSchema() {
				result["content"] = r.Content
				result[toolschema.CompleteDiscoveryKey] = true
			} else {
				result["content"] = truncateToolResultContent(r.Content, "(grep with pattern, head/tail)")
			}
		}
		if r.Data != nil {
			result["data"] = r.Data
		}
	} else {
		result["success"] = false
		// Error is capped at the same chokepoint as Content: any tool that puts
		// subprocess output into Error (bash stderr, build/lint output) would
		// otherwise flood the model context — the field used to escape every
		// compressor cap (review finding; per-tool caps like verify_code's are
		// a tighter first line, this is the backstop for ALL tools).
		const gap = "\n...[OUTPUT TRUNCATED]...\n"
		result["error"] = format.ClipDiagnostic(r.Error, config.DefaultToolResultMaxChars, gap)
		if r.Content != "" {
			result["content"] = format.ClipDiagnostic(r.Content, config.DefaultToolResultMaxChars, gap)
		}
	}

	if r.HookStopReason != "" {
		result["hook_stop_reason"] = r.HookStopReason
		if r.HookStopKind != "" {
			result["hook_stop_kind"] = r.HookStopKind
		}
	}
	return result
}

// truncateToolResultContent caps content at DefaultToolResultMaxChars runes
// (rune-aware so multibyte content can't be split mid-codepoint, which would
// produce invalid UTF-8 in the API payload). hint is appended to the
// truncation notice when non-empty (e.g. "(grep with pattern, head/tail)").
func truncateToolResultContent(content, hint string) string {
	maxChars := config.DefaultToolResultMaxChars
	runes := []rune(content)
	if len(runes) <= maxChars {
		return content
	}
	omitted := 100 - (maxChars * 100 / len(runes))
	suffix := fmt.Sprintf(
		"\n\n⚠ OUTPUT TRUNCATED: showing %d of %d characters (%d%% omitted). Important data may be missing.",
		maxChars, len(runes), omitted)
	if hint != "" {
		suffix += " Use more specific queries " + hint + " to see full content."
	} else {
		suffix += " Use more specific queries to see full content."
	}
	return string(runes[:maxChars]) + suffix
}

// ValidationError represents a tool argument validation error.
type ValidationError struct {
	Field   string
	Message string
}

func (e ValidationError) Error() string {
	return e.Field + ": " + e.Message
}

// NewValidationError creates a new validation error.
func NewValidationError(field, message string) ValidationError {
	return ValidationError{Field: field, Message: message}
}

// GetString extracts a string argument from the args map.
func GetString(args map[string]any, key string) (string, bool) {
	val, ok := args[key]
	if !ok {
		return "", false
	}
	str, ok := val.(string)
	return str, ok
}

// GetStringDefault extracts a string argument with a default value.
func GetStringDefault(args map[string]any, key, defaultVal string) string {
	if val, ok := GetString(args, key); ok {
		return val
	}
	return defaultVal
}

// GetInt extracts an integer argument from the args map.
func GetInt(args map[string]any, key string) (int, bool) {
	val, ok := args[key]
	if !ok {
		return 0, false
	}
	// Gemini may return numbers as float64
	switch v := val.(type) {
	case int:
		return v, true
	case int64:
		return int(v), true
	case float64:
		return int(v), true
	}
	return 0, false
}

// GetIntDefault extracts an integer argument with a default value.
func GetIntDefault(args map[string]any, key string, defaultVal int) int {
	if val, ok := GetInt(args, key); ok {
		return val
	}
	return defaultVal
}

// GetBool extracts a boolean argument from the args map.
func GetBool(args map[string]any, key string) (bool, bool) {
	val, ok := args[key]
	if !ok {
		return false, false
	}
	b, ok := val.(bool)
	return b, ok
}

// GetBoolDefault extracts a boolean argument with a default value.
func GetBoolDefault(args map[string]any, key string, defaultVal bool) bool {
	if val, ok := GetBool(args, key); ok {
		return val
	}
	return defaultVal
}

// isValidGitRef checks that a git ref (branch, tag, commit) doesn't start with
// a dash, which would cause git to interpret it as a command-line option.
// Git's own naming rules already forbid refs starting with -, but we enforce
// it here to prevent option injection via exec.Command arguments.
func isValidGitRef(ref string) bool {
	return ref != "" && ref[0] != '-'
}

// DiffHandler is the interface for prompting user approval of file changes.
type DiffHandler interface {
	// PromptDiff displays a diff preview and waits for user approval.
	// Returns true if user approved, false if rejected.
	PromptDiff(ctx context.Context, filePath, oldContent, newContent, toolName string, isNewFile bool) (bool, error)
}

// skipDiffKey is a context key to signal that diff approval should be skipped.
// Used during delegated plan execution where the plan itself was already approved.
type skipDiffKeyType struct{}

// ContextWithSkipDiff returns a context that signals tools to skip diff approval prompts.
func ContextWithSkipDiff(ctx context.Context) context.Context {
	return context.WithValue(ctx, skipDiffKeyType{}, true)
}

// ShouldSkipDiff checks whether diff approval should be skipped for this context.
func ShouldSkipDiff(ctx context.Context) bool {
	v, _ := ctx.Value(skipDiffKeyType{}).(bool)
	return v
}

// StreamingToolResult represents a tool result that streams its output.
type StreamingToolResult struct {
	Chunks <-chan string   // Chunks of output
	Done   <-chan struct{} // Signals completion
	Error  <-chan error    // Error channel
}

// StreamingTool is an optional interface for tools with large outputs.
// Tools implementing this interface can stream results incrementally
// instead of returning all content at once.
type StreamingTool interface {
	Tool
	// ExecuteStreaming runs the tool with streaming output.
	ExecuteStreaming(ctx context.Context, args map[string]any) (*StreamingToolResult, error)
	// SupportsStreaming returns true if the tool supports streaming.
	SupportsStreaming() bool
}

// CollectStreamingResult collects all chunks from a streaming result.
// Returns the complete content and any error that occurred.
//
// Note: uses strings.Builder for content accumulation. The previous
// `content += chunk` form was O(n²) — for a 1k-chunk stream of 100 bytes
// each, the realloc-and-copy storm dominated wall time. The actual
// streaming path in executor.executeStreamingTool already uses Builder;
// this is the public helper kept consistent.
func CollectStreamingResult(sr *StreamingToolResult) (string, error) {
	if sr == nil {
		return "", nil
	}

	var content strings.Builder
	for {
		select {
		case chunk, ok := <-sr.Chunks:
			if !ok {
				// Chunks channel closed, check for error
				select {
				case err := <-sr.Error:
					if err != nil {
						return content.String(), err
					}
				default:
				}
				return content.String(), nil
			}
			content.WriteString(chunk)
		case err := <-sr.Error:
			if err != nil {
				return content.String(), err
			}
		case <-sr.Done:
			// Drain remaining chunks
			for chunk := range sr.Chunks {
				content.WriteString(chunk)
			}
			// Check for any error that was sent before complete() closed the channels.
			select {
			case err := <-sr.Error:
				if err != nil {
					return content.String(), err
				}
			default:
			}
			return content.String(), nil
		}
	}
}

// NewStreamingToolResult creates a new streaming result with the given buffer sizes.
func NewStreamingToolResult(chunkBuffer int) (*StreamingToolResult, chan<- string, chan<- error, func()) {
	chunks := make(chan string, chunkBuffer)
	done := make(chan struct{})
	errChan := make(chan error, 1)

	complete := func() {
		close(chunks)
		close(done)
	}

	return &StreamingToolResult{
		Chunks: chunks,
		Done:   done,
		Error:  errChan,
	}, chunks, errChan, complete
}
