package client

import (
	"context"
	"fmt"
	"reflect"
	"time"

	"gokin/internal/config"

	"google.golang.org/genai"
)

// Default base URLs for API providers.
// DefaultAnthropicBaseURL is the fallback endpoint inside AnthropicClient when
// a provider doesn't set its own BaseURL. The anthropic provider itself has
// been removed from Providers/factory in v0.65.0, but GLM/DeepSeek/Kimi still
// route through AnthropicClient in compat mode with explicit BaseURL values
// that override this constant, so keeping it here avoids accidental requests
// against api.anthropic.com.
const (
	DefaultAnthropicBaseURL = "https://api.anthropic.com"
	DefaultKimiBaseURL      = config.KimiBaseURL
	DefaultGLMBaseURL       = "https://api.z.ai/api/anthropic"
	// DefaultDeepSeekBaseURL points at DeepSeek's Anthropic-compatible
	// endpoint. The root https://api.deepseek.com serves the OpenAI-compat
	// API (chat/completions); `/anthropic` returns /v1/messages with the
	// Claude wire format our AnthropicClient understands for Flash and V4 Pro.
	DefaultDeepSeekBaseURL = "https://api.deepseek.com/anthropic"
)

// ModelInfo contains information about an available model.
type ModelInfo struct {
	ID          string // Model identifier (e.g., "glm-5.2", "deepseek-v4-pro")
	Name        string // Human-readable name
	Description string // Short description
	Provider    string // Provider: "glm", "deepseek", "kimi", or "ollama"
	BaseURL     string // Custom base URL for Anthropic-compatible APIs
	Legacy      bool   // Still selectable but not offered on a fresh setup
}

// AvailableModels is the list of supported models across all providers.
//
// Gemini was removed in v0.65 — the provider isn't in config.Providers and
// factory.go has no "gemini" case, so any Gemini ID listed here would show
// up in /model output but fail to switch (autoDetectClient fallback can't
// route it). Five legacy entries were removed in v0.78.29.
var AvailableModels = []ModelInfo{
	// GLM models (via Anthropic-compatible API on Z.AI)
	{
		ID:          "glm-5.4",
		Name:        "GLM-5.4",
		Description: "Flagship · vision · 1M · Coding Plan",
		Provider:    "glm",
		BaseURL:     DefaultGLMBaseURL,
	},
	{
		ID:          "glm-5.3",
		Name:        "GLM-5.3",
		Description: "Coding · 1M · 128K output · Coding Plan",
		Provider:    "glm",
		BaseURL:     DefaultGLMBaseURL,
	},
	{
		ID:          "glm-5.3-flash",
		Name:        "GLM-5.3 Flash",
		Description: "Fast coding · vision · 1M · Coding Plan",
		Provider:    "glm",
		BaseURL:     DefaultGLMBaseURL,
	},
	{
		ID:          "glm-5.3-flashx",
		Name:        "GLM-5.3 FlashX",
		Description: "High speed · vision · 1M · pay-as-you-go API",
		Provider:    "glm",
		BaseURL:     DefaultGLMBaseURL,
	},
	{
		ID:          "glm-5.2",
		Name:        "GLM-5.2",
		Description: "Legacy GLM model, 1M context, verify API access",
		Legacy:      true,
		Provider:    "glm",
		BaseURL:     DefaultGLMBaseURL,
	},
	{
		ID:          "glm-5.1",
		Name:        "GLM-5.1",
		Description: "Legacy GLM model, verify API access",
		Legacy:      true,
		Provider:    "glm",
		BaseURL:     DefaultGLMBaseURL,
	},
	{
		ID:          "glm-5",
		Name:        "GLM-5",
		Description: "Legacy GLM model, verify API access",
		Legacy:      true,
		Provider:    "glm",
		BaseURL:     DefaultGLMBaseURL,
	},
	{
		ID:          "glm-5-turbo",
		Name:        "GLM-5 Turbo",
		Description: "Legacy GLM-5 variant, verify API access",
		Legacy:      true,
		Provider:    "glm",
		BaseURL:     DefaultGLMBaseURL,
	},
	{
		ID:          "glm-4.7",
		Name:        "GLM-4.7",
		Description: "Legacy coding model, verify API access",
		Legacy:      true,
		Provider:    "glm",
		BaseURL:     DefaultGLMBaseURL,
	},
	{
		ID:          "glm-4.5",
		Name:        "GLM-4.5",
		Description: "Legacy GLM model, verify API access",
		Legacy:      true,
		Provider:    "glm",
		BaseURL:     DefaultGLMBaseURL,
	},
	{
		ID:          "deepseek-flash",
		Name:        "DeepSeek Flash",
		Description: "V4.1 Flash · vision · 1M · reasoning",
		Provider:    "deepseek",
		BaseURL:     DefaultDeepSeekBaseURL,
	},
	// DeepSeek Pro and the still-accepted V4 Flash alias.
	{
		ID:          "deepseek-v4-pro",
		Name:        "DeepSeek V4 Pro",
		Description: "Flagship reasoning · 1M · Strong tier",
		Provider:    "deepseek",
		BaseURL:     DefaultDeepSeekBaseURL,
	},
	{
		ID:          "deepseek-v4-flash",
		Name:        "DeepSeek V4 Flash",
		Description: "Legacy alias served by deepseek-flash",
		Legacy:      true,
		Provider:    "deepseek",
		BaseURL:     DefaultDeepSeekBaseURL,
	},
	// Subscription model IDs differ from the developer platform's kimi-k* IDs.
	// https://www.kimi.com/code/docs/en/kimi-code/models
	{
		ID:          config.DefaultKimiModel,
		Name:        "Kimi K3.2 Flash",
		Description: "Plus+ · 1M · vision · always-on reasoning",
		Provider:    "kimi",
		BaseURL:     DefaultKimiBaseURL,
	},
	{
		ID:          config.KimiProModel,
		Name:        "Kimi K3.1 Pro",
		Description: "Plus up to 256K · Pro+ 1M · vision · reasoning",
		Provider:    "kimi",
		BaseURL:     DefaultKimiBaseURL,
	},
	{
		ID:          "k3.1-pro-highspeed",
		Name:        "Kimi K3.1 Pro Highspeed",
		Description: "Pro+ · 1M · about 2x quota usage · vision",
		Provider:    "kimi",
		BaseURL:     DefaultKimiBaseURL,
	},
	{ID: "k3", Name: "Kimi K3", Description: "Previous generation, up to 1M by plan, retiring", Legacy: true, Provider: "kimi", BaseURL: DefaultKimiBaseURL},
	{ID: "k3-256k", Name: "Kimi K3 256K", Description: "Previous generation, 256K context, retiring", Legacy: true, Provider: "kimi", BaseURL: DefaultKimiBaseURL},
	{ID: "kimi-for-coding", Name: "Kimi K2.8 Preview", Description: "Legacy alias, moves to K3.2 Flash on 2027-01-12", Legacy: true, Provider: "kimi", BaseURL: DefaultKimiBaseURL},
	{ID: "kimi-for-coding-highspeed", Name: "Kimi K2.7 Code Highspeed", Description: "256K context, retiring 2027-01-12", Legacy: true, Provider: "kimi", BaseURL: DefaultKimiBaseURL},
	// Ollama (local models - use exact name from 'ollama list')
	{
		ID:          config.GetProvider("ollama").DefaultModel,
		Name:        "Ollama (Local)",
		Description: "Local tags from gokin models ollama --installed",
		Provider:    "ollama",
	},
}

// GetModelsForProvider returns models filtered by provider.
func GetModelsForProvider(provider string) []ModelInfo {
	var models []ModelInfo
	for _, m := range AvailableModels {
		if m.Provider == provider {
			models = append(models, m)
		}
	}
	return models
}

// IsValidModel checks if a model ID is valid.
func IsValidModel(modelID string) bool {
	for _, m := range AvailableModels {
		if m.ID == modelID {
			return true
		}
	}
	return false
}

// GetModelInfo returns information about a specific model.
func GetModelInfo(modelID string) (ModelInfo, bool) {
	for _, m := range AvailableModels {
		if m.ID == modelID {
			return m, true
		}
	}
	return ModelInfo{}, false
}

// Client defines the interface for AI model interactions.
type Client interface {
	// SendMessage sends a message and returns a streaming response.
	SendMessage(ctx context.Context, message string) (*StreamingResponse, error)

	// SendMessageWithHistory sends a message with conversation history.
	SendMessageWithHistory(ctx context.Context, history []*genai.Content, message string) (*StreamingResponse, error)

	// SendFunctionResponse sends function call results back to the model.
	SendFunctionResponse(ctx context.Context, history []*genai.Content, results []*genai.FunctionResponse) (*StreamingResponse, error)

	// SetTools sets the tools available for the model to use.
	SetTools(tools []*genai.Tool)

	// SetRateLimiter sets the rate limiter for API calls.
	SetRateLimiter(limiter any)

	// CountTokens counts tokens for the given contents.
	CountTokens(ctx context.Context, contents []*genai.Content) (*genai.CountTokensResponse, error)

	// GetModel returns the model name.
	GetModel() string

	// SetModel changes the model for this client.
	SetModel(modelName string)

	// WithModel returns a new client configured for the specified model.
	WithModel(modelName string) Client

	// GetRawClient returns the underlying client for direct API access.
	GetRawClient() any

	// SetSystemInstruction sets the system-level instruction for the model.
	// This is passed via the API's native system instruction parameter
	// rather than being injected as a user message in the conversation history.
	SetSystemInstruction(instruction string)

	// SetTurnContext supplies current ephemeral task state in user messages.
	// Implicit-cache clients retain labeled point-in-time snapshots on the
	// wire, never in persisted history. ResetConversationCache must be called
	// at conversation ownership boundaries. Empty string clears current state.
	SetTurnContext(turnContext string)

	// SetThinkingBudget configures the thinking/reasoning budget for the next request.
	// budget=0 disables optional thinking. Always-on GLM models instead use
	// low effort; positive budgets map to low/high/max, unless explicitly overridden.
	SetThinkingBudget(budget int32)

	// Close closes the client connection.
	Close() error
}

// isNilClient detects both a nil interface and an interface containing a typed
// nil pointer. The latter otherwise passes `client != nil` and panics only when
// a method is invoked later.
func isNilClient(client Client) bool {
	if client == nil {
		return true
	}
	value := reflect.ValueOf(client)
	switch value.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Ptr, reflect.Slice:
		return value.IsNil()
	default:
		return false
	}
}

func sameClientInstance(left, right Client) bool {
	if isNilClient(left) || isNilClient(right) {
		return false
	}
	lv, rv := reflect.ValueOf(left), reflect.ValueOf(right)
	if lv.Type() != rv.Type() || lv.Kind() != reflect.Ptr {
		return false
	}
	return lv.Pointer() == rv.Pointer()
}

// sessionClientCloner creates an isolated mutable wrapper while retaining the
// provider transport owned by a pooled prototype. Client runtime state (tools,
// prompt, thinking budget, callbacks) must never be shared between App/session
// instances.
type sessionClientCloner interface {
	cloneForSession() Client
}

// AuxiliaryClientCloner lets client decorators outside this package preserve
// their behavior while cloning the mutable provider beneath them. The built-in
// provider clients use the private sessionClientCloner contract; wrappers such
// as an agent's invocation-budget meter cannot implement that package-private
// method, so without this bridge CloneForAuxiliary would silently return the
// shared foreground wrapper.
type AuxiliaryClientCloner interface {
	CloneForAuxiliaryClient() (Client, bool)
}

type AuxiliaryModelClientCloner interface {
	CloneForAuxiliaryModel(string) (Client, bool, error)
}

func cloneClientForSession(prototype Client) (Client, error) {
	if isNilClient(prototype) {
		return nil, fmt.Errorf("cannot clone nil client prototype")
	}
	cloner, ok := prototype.(sessionClientCloner)
	if !ok {
		return nil, fmt.Errorf("client type %T does not support isolated session clones", prototype)
	}
	clone := cloner.cloneForSession()
	if isNilClient(clone) {
		return nil, fmt.Errorf("client type %T returned a nil session clone", prototype)
	}
	if sameClientInstance(clone, prototype) {
		return nil, fmt.Errorf("client type %T returned the shared session prototype", prototype)
	}
	return clone, nil
}

// CloneForAuxiliary creates an isolated client for internal summaries,
// semantic scoring and error reflection. These calls need the same provider
// transport and rate limiter, but must not inherit foreground-only mutable
// request state: tool schemas can make a summary return function calls,
// extended thinking adds minutes of avoidable latency, and status callbacks
// would make a background extraction masquerade as foreground activity.
//
// The boolean is false for lightweight/test clients that do not implement the
// production session-clone contract; callers may safely use the returned base
// client in that case because this function never mutates it.
func CloneForAuxiliary(base Client) (Client, bool) {
	clone, isolated, err := CloneForAuxiliaryWithModel(base, "")
	if err != nil && isolated {
		return &auxiliaryModelErrorClient{Client: clone, err: err}, true
	}
	return clone, isolated
}

// CloneForAuxiliaryWithModel keeps execution guards and invocation meters while
// an explicit hook model takes precedence over the default small-model choice.
func CloneForAuxiliaryWithModel(base Client, selection string) (Client, bool, error) {
	if isNilClient(base) {
		return base, false, nil
	}
	var clone Client
	if cloner, ok := base.(AuxiliaryModelClientCloner); ok {
		var isolated bool
		var err error
		clone, isolated, err = cloner.CloneForAuxiliaryModel(selection)
		if !isolated || isNilClient(clone) || sameClientInstance(clone, base) {
			return base, false, err
		}
		if err != nil {
			return clone, true, err
		}
	} else if cloner, ok := base.(AuxiliaryClientCloner); ok {
		var isolated bool
		clone, isolated = cloner.CloneForAuxiliaryClient()
		if !isolated || isNilClient(clone) || sameClientInstance(clone, base) {
			return base, false, nil
		}
	} else {
		var err error
		clone, err = cloneClientForSession(base)
		if err != nil {
			return base, false, nil
		}
	}
	clone.SetTools(nil)
	clone.SetSystemInstruction("")
	clone.SetTurnContext("")
	clone.SetThinkingBudget(0)
	if setter, ok := clone.(interface{ SetStatusCallback(StatusCallback) }); ok {
		setter.SetStatusCallback(nil)
	}
	disableDirectHealthTracking(clone)
	var model string
	var err error
	if selection == "" {
		model, err = ResolveSmallFastModel(clone)
	} else {
		provider := ""
		if identified, ok := clone.(ProviderIdentity); ok {
			provider = identified.GetProvider()
		}
		model, err = config.ResolveModelAlias(provider, clone.GetModel(), selection)
		if err == nil {
			err = config.ValidateModelSelection(provider, clone.GetModel(), model)
		}
	}
	if err != nil {
		return clone, true, err
	}
	if model != clone.GetModel() {
		clone.SetModel(model)
	}
	return clone, true, nil
}

// TokenCountAccuracy is an optional capability for clients whose CountTokens
// implementation is an estimate rather than a provider-side tokenizer call.
// A nil error alone does not imply an exact count.
type TokenCountAccuracy interface {
	TokenCountIsEstimate() bool
}

// TokenCountWithAccuracy is an optional per-call variant used when accuracy
// can change at runtime (for example, native Anthropic falling back to a local
// estimate after its count endpoint fails).
type TokenCountWithAccuracy interface {
	CountTokensWithAccuracy(ctx context.Context, contents []*genai.Content) (*genai.CountTokensResponse, bool, error)
}

// TokenCountCacheKey is an optional capability that contributes client-side
// request state to token-count cache keys. System instructions and tool schemas
// consume context even though they are not present in contents.
type TokenCountCacheKey interface {
	TokenCountCacheKey() string
}

// ProviderIdentity is an optional capability for clients that know which
// backend served the current response. It is intentionally not part of Client
// so external/test implementations remain source-compatible.
type ProviderIdentity interface {
	GetProvider() string
}

// RateLimiter interface for rate limiting API calls (optional).
type RateLimiter interface {
	AcquireWithContext(ctx context.Context, tokens int64) error
	ReturnTokens(requests int, tokens int64)
	EstimateWaitTime(tokens int64) time.Duration
}

// RateLimitMetadata contains rate limit information from the API provider.
type RateLimitMetadata struct {
	RequestsLimit     int64
	RequestsRemaining int64
	RequestsReset     time.Duration
	TokensLimit       int64
	TokensRemaining   int64
	TokensReset       time.Duration
}

// StreamingResponse represents a streaming response from the model.
type StreamingResponse struct {
	// Chunks is a channel that receives response chunks.
	Chunks <-chan ResponseChunk

	// Done is closed when the response is complete.
	Done <-chan struct{}
}

// ResponseChunk represents a single chunk in a streaming response.
type ResponseChunk struct {
	// Text contains any text content in this chunk.
	Text string

	// Thinking contains extended thinking content (Anthropic API).
	Thinking string

	// FunctionCalls contains any function calls in this chunk.
	FunctionCalls []*genai.FunctionCall

	// Parts contains the original parts from the response (with ThoughtSignature).
	Parts []*genai.Part

	// Error contains any error that occurred.
	Error error

	// Done indicates if this is the final chunk.
	Done bool

	// FinishReason indicates why the response finished.
	FinishReason genai.FinishReason

	// InputTokens from API usage metadata (if available).
	InputTokens int

	// OutputTokens from API usage metadata (if available).
	OutputTokens int

	// CacheCreationInputTokens reported by the provider.
	CacheCreationInputTokens int

	// CacheReadInputTokens reported by the provider.
	CacheReadInputTokens int

	// RateLimit from provider (if available).
	RateLimit *RateLimitMetadata
}

// Response represents a complete response from the model.
type Response struct {
	// MessageID identifies an observed model round without rewriting tool IDs.
	MessageID string
	// Text is the accumulated text response.
	Text string

	// Thinking is the accumulated extended thinking content (Anthropic API).
	Thinking string

	// FunctionCalls contains all function calls from the response.
	FunctionCalls []*genai.FunctionCall

	// Parts contains all original parts from the response (with ThoughtSignature).
	Parts []*genai.Part

	// FinishReason indicates why the response finished.
	FinishReason genai.FinishReason

	// InputTokens from API usage metadata (prompt tokens, if available).
	InputTokens int

	// OutputTokens from API usage metadata (completion tokens, if available).
	OutputTokens int

	// CacheCreationInputTokens reported by the provider.
	CacheCreationInputTokens int

	// CacheReadInputTokens reported by the provider.
	CacheReadInputTokens int

	// RateLimit from provider (if available).
	RateLimit *RateLimitMetadata
}

// TotalInputTokens returns the complete prompt-side token count for one
// provider response. Anthropic-compatible caching APIs report uncached input,
// cache creation, and cache reads as disjoint fields; callers that display,
// aggregate, rate-limit, or price the prompt must sum all three exactly once.
func (r *Response) TotalInputTokens() int {
	if r == nil {
		return 0
	}
	return max(r.InputTokens, 0) +
		max(r.CacheCreationInputTokens, 0) +
		max(r.CacheReadInputTokens, 0)
}

// Collect collects all chunks from a streaming response into a single
// Response. Parallels ProcessStream's accumulator — including the
// FunctionCall→Parts back-fill so callers can pass Response.Parts to
// subsequent buildAssistantMessage calls for tool-result round-trips.
// Without the back-fill, Parts would lose tool_use IDs and the model's
// next turn would fail with "tool_use_id not found".
func (sr *StreamingResponse) Collect() (*Response, error) {
	resp := &Response{}
	fcInParts := make(map[*genai.FunctionCall]bool)

	for chunk := range sr.Chunks {
		if chunk.Error != nil {
			// Return accumulated partial response alongside the error
			return resp, chunk.Error
		}

		resp.Text += chunk.Text
		resp.Thinking += chunk.Thinking
		resp.FunctionCalls = append(resp.FunctionCalls, chunk.FunctionCalls...)

		// Accumulate original parts first; track which FunctionCalls they
		// already carry so we don't duplicate below.
		for _, part := range chunk.Parts {
			if part != nil {
				resp.Parts = append(resp.Parts, part)
				if part.FunctionCall != nil {
					fcInParts[part.FunctionCall] = true
				}
			}
		}

		// Back-fill Parts from FunctionCalls that weren't already emitted
		// as structured parts. Anthropic-compatible providers (GLM,
		// DeepSeek) stream tool calls as FunctionCall-only, without
		// Part wrappers; this keeps Response.Parts usable for history
		// reconstruction in SendFunctionResponse.
		for _, fc := range chunk.FunctionCalls {
			if !fcInParts[fc] {
				resp.Parts = append(resp.Parts, &genai.Part{FunctionCall: fc})
			}
		}

		if chunk.Done {
			resp.FinishReason = chunk.FinishReason
		}

		// Keep the latest non-zero usage metadata (typically from the final chunk).
		// All providers (Gemini, Anthropic, OpenAI) report cumulative totals,
		// not per-chunk deltas, so use assignment (=) not addition (+=).
		if chunk.InputTokens > 0 {
			resp.InputTokens = chunk.InputTokens
		}
		if chunk.OutputTokens > 0 {
			resp.OutputTokens = chunk.OutputTokens
		}
		if chunk.CacheCreationInputTokens > 0 {
			resp.CacheCreationInputTokens = chunk.CacheCreationInputTokens
		}
		if chunk.CacheReadInputTokens > 0 {
			resp.CacheReadInputTokens = chunk.CacheReadInputTokens
		}
		if chunk.RateLimit != nil {
			resp.RateLimit = chunk.RateLimit
		}
	}

	return resp, nil
}

// CollectContext is the cancellation-aware form of Collect. Auxiliary model
// calls (summarization, semantic scoring, session-memory extraction) have a
// model-round context but no streaming UI handler. Using Collect there used to
// lose context.Cause when a producer reacted to cancellation by quietly
// closing Chunks before it could enqueue a terminal error: the expired round
// was then misclassified as a successful empty response. ProcessStream already
// handles that close-vs-cancel race and preserves partial-response telemetry.
func (sr *StreamingResponse) CollectContext(ctx context.Context) (*Response, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	return ProcessStream(ctx, sr, &StreamHandler{})
}
