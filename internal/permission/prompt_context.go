package permission

import "context"

type promptHandlerKey struct{}
type promptInputKey struct{}

type PromptInput struct {
	ToolUseID string
	ToolName  string
	Args      map[string]any
	MCPServer *MCPServerInfo
}

type MCPServerInfo struct {
	Name   string `json:"name"`
	Source string `json:"source"`
}

// ContextWithPromptHandler supplies an invocation-scoped approval UI. It does
// not change policy: explicit denies/dontAsk and revision checks still apply.
func ContextWithPromptHandler(ctx context.Context, handler PromptHandler) context.Context {
	return context.WithValue(ctx, promptHandlerKey{}, handler)
}
func PromptHandlerFromContext(ctx context.Context) PromptHandler {
	handler, _ := ctx.Value(promptHandlerKey{}).(PromptHandler)
	return handler
}
func ContextWithPromptInput(ctx context.Context, input PromptInput) context.Context {
	return context.WithValue(ctx, promptInputKey{}, input)
}
func PromptInputFromContext(ctx context.Context) (PromptInput, bool) {
	input, ok := ctx.Value(promptInputKey{}).(PromptInput)
	return input, ok
}
